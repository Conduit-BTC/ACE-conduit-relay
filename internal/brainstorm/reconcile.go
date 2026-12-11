package brainstorm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/conduit-market/newrelay/internal/config"
	"github.com/conduit-market/newrelay/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Reconciler struct {
	cfg *config.Config
	db  *pgxpool.Pool
}

func NewReconciler(cfg *config.Config, db *pgxpool.Pool) *Reconciler {
	return &Reconciler{cfg: cfg, db: db}
}

// IngestEvent routes any verified Nostr event into normalized domain tables for fast feed queries.
func (r *Reconciler) IngestEvent(ctx context.Context, ev nostr.Event, originRelay string) error {
	switch ev.Kind {
	case domain.KindDeletion:
		return r.ReconcileDeletion(ctx, ev)
	case domain.KindProfile:
		return r.ReconcileProfile(ctx, ev, originRelay)
	case domain.KindNIP85UserAssert:
		return r.ReconcileWoTAssertion(ctx, ev, originRelay)
	case domain.KindShippingOption:
		return r.ReconcileShippingOption(ctx, ev, originRelay)
	case domain.KindProductListing:
		return r.ReconcileListing(ctx, ev, originRelay)
	case domain.KindCalendarDate, domain.KindCalendarTime, domain.KindCalendarSeries:
		return r.ReconcileCalendarOccurrence(ctx, ev)
	case domain.KindEventMarket:
		return r.ReconcileEventMarket(ctx, ev)
	case domain.KindMerchantBooth:
		return r.ReconcileMerchantBooth(ctx, ev)
	case domain.KindLabel:
		return r.ReconcileLabel(ctx, ev, originRelay != "conduit")
	case domain.KindContacts:
		return r.ReconcileFollows(ctx, ev)
	case domain.KindReaction, domain.KindComment, domain.KindZapReceipt:
		return r.ReconcileSocialSignal(ctx, ev)
	default:
		return nil
	}
}

func (r *Reconciler) IsTombstoned(ctx context.Context, pubkey, eventID, coordinate string, createdAt int64) bool {
	if r == nil || r.db == nil {
		return false
	}
	var blocked bool
	_ = r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.event_deletions
			WHERE pubkey = $1
			  AND (
			      target_event_id = $2
			      OR (target_coordinate = $3 AND $3 <> '' AND deleted_up_to_ts >= $4)
			  )
		)`, pubkey, eventID, coordinate, createdAt).Scan(&blocked)
	return blocked
}

func (r *Reconciler) IsEventTombstoned(ctx context.Context, ev nostr.Event) bool {
	if r == nil || r.db == nil || ev.Kind == domain.KindDeletion {
		return false
	}
	pk := ev.PubKey.Hex()
	var coord string
	if ev.Kind >= 30000 && ev.Kind < 40000 {
		dTag, _ := domain.ExtractIndexedTagValues(ev.Tags)
		coord = fmt.Sprintf("%d:%s:%s", ev.Kind, pk, dTag)
	}
	return r.IsTombstoned(ctx, pk, ev.ID.Hex(), coord, int64(ev.CreatedAt))
}

func (r *Reconciler) IsTrustedAssertionSigner(ev nostr.Event) bool {
	if r == nil || r.cfg == nil || len(r.cfg.BrainstormTrustedSigners) == 0 {
		return true
	}
	return slices.Contains(r.cfg.BrainstormTrustedSigners, ev.PubKey.Hex())
}

func (r *Reconciler) isTombstoned(ctx context.Context, pubkey, eventID, coordinate string, createdAt int64) bool {
	return r.IsTombstoned(ctx, pubkey, eventID, coordinate, createdAt)
}

func (r *Reconciler) evaluatePolicy(texts ...string) (status string, reason *string) {
	if len(r.cfg.BlockedKeywords) == 0 {
		return "allowed", nil
	}
	combined := strings.ToLower(strings.Join(texts, " "))
	for _, kw := range r.cfg.BlockedKeywords {
		if kw != "" && strings.Contains(combined, kw) {
			msg := "matched blocked keyword policy: " + kw
			return "blocked", &msg
		}
	}
	return "allowed", nil
}

func (r *Reconciler) ReconcileDeletion(ctx context.Context, ev nostr.Event) error {
	pk := ev.PubKey.Hex()
	delID := ev.ID.Hex()
	delTS := int64(ev.CreatedAt)
	var touchedShipping bool

	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "e":
			targetID := strings.ToLower(strings.TrimSpace(tag[1]))
			if !nostr.IsValid32ByteHex(targetID) {
				continue
			}
			_, _ = r.db.Exec(ctx, `
				INSERT INTO public.event_deletions (deletion_event_id, pubkey, target_event_id, deleted_up_to_ts)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (pubkey, target_event_id) WHERE target_event_id IS NOT NULL
				DO UPDATE SET deleted_up_to_ts = GREATEST(public.event_deletions.deleted_up_to_ts, EXCLUDED.deleted_up_to_ts)`,
				delID, pk, targetID, delTS)

			_, _ = r.db.Exec(ctx, `DELETE FROM public.nostr_events WHERE id = $1 AND pubkey = $2`, targetID, pk)
			_, _ = r.db.Exec(ctx, `UPDATE public.marketplace_listings SET status = 'hidden' WHERE event_id = $1 AND pubkey = $2`, targetID, pk)
			if cmd, sErr := r.db.Exec(ctx, `DELETE FROM public.shipping_options WHERE event_id = $1 AND pubkey = $2`, targetID, pk); sErr == nil && cmd.RowsAffected() > 0 {
				touchedShipping = true
			}
			_, _ = r.db.Exec(ctx, `UPDATE public.event_markets SET status = 'closed' WHERE event_id = $1 AND organizer_pubkey = $2`, targetID, pk)
			_, _ = r.db.Exec(ctx, `UPDATE public.calendar_occurrences SET status = 'cancelled' WHERE event_id = $1 AND organizer_pubkey = $2`, targetID, pk)
			_, _ = r.db.Exec(ctx, `UPDATE public.merchant_booths SET status = 'declined' WHERE event_id = $1 AND merchant_pubkey = $2`, targetID, pk)

		case "a":
			parts := strings.SplitN(tag[1], ":", 3)
			if len(parts) != 3 || strings.ToLower(strings.TrimSpace(parts[1])) != pk {
				continue
			}
			kindNum, kErr := strconv.Atoi(strings.TrimSpace(parts[0]))
			if kErr != nil || kindNum < 30000 || kindNum >= 40000 {
				continue
			}
			// Preserve the addressable `d` identifier verbatim per NIP-01 so `mug` and ` mug ` remain distinct
			dPart := parts[2]
			coord := fmt.Sprintf("%d:%s:%s", kindNum, pk, dPart)

			_, _ = r.db.Exec(ctx, `
				INSERT INTO public.event_deletions (deletion_event_id, pubkey, target_coordinate, deleted_up_to_ts)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (pubkey, target_coordinate) WHERE target_coordinate IS NOT NULL
				DO UPDATE SET deleted_up_to_ts = GREATEST(public.event_deletions.deleted_up_to_ts, EXCLUDED.deleted_up_to_ts)`,
				delID, pk, coord, delTS)

			_, _ = r.db.Exec(ctx, `DELETE FROM public.nostr_events WHERE kind = $1 AND pubkey = $2 AND d_tag = $3 AND created_at <= $4`, kindNum, pk, dPart, delTS)
			_, _ = r.db.Exec(ctx, `UPDATE public.marketplace_listings SET status = 'hidden' WHERE coordinate = $1 AND pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS)
			if cmd, sErr := r.db.Exec(ctx, `DELETE FROM public.shipping_options WHERE coordinate = $1 AND pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS); sErr == nil && cmd.RowsAffected() > 0 {
				touchedShipping = true
			}
			_, _ = r.db.Exec(ctx, `UPDATE public.event_markets SET status = 'closed' WHERE coordinate = $1 AND organizer_pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS)
			_, _ = r.db.Exec(ctx, `UPDATE public.calendar_occurrences SET status = 'cancelled' WHERE coordinate = $1 AND organizer_pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS)
			_, _ = r.db.Exec(ctx, `UPDATE public.merchant_booths SET status = 'declined' WHERE coordinate = $1 AND merchant_pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS)
		}
	}
	if touchedShipping {
		r.refreshMerchantShippingDerivedState(ctx, pk)
	}
	return nil
}

func (r *Reconciler) ReconcileProfile(ctx context.Context, ev nostr.Event, _ string) error {
	p, err := domain.ParseProfile(ev)
	if err != nil {
		return err
	}
	rawJSON := marshalJSONStr(ev)
	hoursJSON := "{}"
	if p.OpeningHours != nil {
		hoursJSON = marshalJSONStr(p.OpeningHours)
	}
	policyStatus, policyReason := r.evaluatePolicy(p.Name, p.DisplayName, p.About)

	var linkedPtr *string
	if p.LinkedSocialPubkey != "" {
		linkedPtr = &p.LinkedSocialPubkey
	}

	readiness := 0.0
	if p.HasCompleteProfile {
		readiness += 0.4
	}
	if p.HasValidLUD16 {
		readiness += 0.3
	}

	_, err = r.db.Exec(ctx, `
		INSERT INTO public.profiles (
			pubkey, npub, name, display_name, about, picture, banner, website,
			nip05, lud16, payment_preference, linked_social_pubkey,
			merchant_categories, service_areas, supported_fulfillment,
			return_policy, cancellation_policy, fulfillment_terms, opening_hours,
			has_complete_profile, has_valid_lud16, readiness_score,
			policy_status, policy_reason, active_listing_cap,
			kind0_created_at, raw_kind0_event
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			$9, $10, $11, $12,
			$13, $14, $15,
			$16, $17, $18, $19,
			$20, $21, $22,
			$23, $24, $25,
			$26, $27
		)
		ON CONFLICT (pubkey) DO UPDATE SET
			npub = EXCLUDED.npub,
			name = EXCLUDED.name,
			display_name = EXCLUDED.display_name,
			about = EXCLUDED.about,
			picture = EXCLUDED.picture,
			banner = EXCLUDED.banner,
			website = EXCLUDED.website,
			nip05 = EXCLUDED.nip05,
			lud16 = EXCLUDED.lud16,
			payment_preference = EXCLUDED.payment_preference,
			linked_social_pubkey = COALESCE(EXCLUDED.linked_social_pubkey, public.profiles.linked_social_pubkey),
			merchant_categories = CASE WHEN cardinality(EXCLUDED.merchant_categories) > 0 THEN EXCLUDED.merchant_categories ELSE public.profiles.merchant_categories END,
			service_areas = CASE WHEN cardinality(EXCLUDED.service_areas) > 0 THEN EXCLUDED.service_areas ELSE public.profiles.service_areas END,
			supported_fulfillment = CASE WHEN cardinality(EXCLUDED.supported_fulfillment) > 0 THEN EXCLUDED.supported_fulfillment ELSE public.profiles.supported_fulfillment END,
			return_policy = COALESCE(NULLIF(EXCLUDED.return_policy, ''), public.profiles.return_policy),
			cancellation_policy = COALESCE(NULLIF(EXCLUDED.cancellation_policy, ''), public.profiles.cancellation_policy),
			fulfillment_terms = COALESCE(NULLIF(EXCLUDED.fulfillment_terms, ''), public.profiles.fulfillment_terms),
			opening_hours = CASE WHEN EXCLUDED.opening_hours <> '{}'::jsonb THEN EXCLUDED.opening_hours ELSE public.profiles.opening_hours END,
			has_complete_profile = EXCLUDED.has_complete_profile,
			has_valid_lud16 = EXCLUDED.has_valid_lud16,
			readiness_score = LEAST(1.0, EXCLUDED.readiness_score + CASE WHEN public.profiles.has_shipping_or_pickup THEN 0.3 ELSE 0.0 END),
			policy_status = CASE WHEN public.profiles.policy_status = 'blocked' THEN 'blocked' ELSE EXCLUDED.policy_status END,
			policy_reason = COALESCE(public.profiles.policy_reason, EXCLUDED.policy_reason),
			kind0_created_at = EXCLUDED.kind0_created_at,
			raw_kind0_event = EXCLUDED.raw_kind0_event
		WHERE EXCLUDED.kind0_created_at >= public.profiles.kind0_created_at`,
		p.Pubkey, p.Npub, p.Name, p.DisplayName, p.About, p.Picture, p.Banner, p.Website,
		p.NIP05, p.LUD16, p.PaymentPreference, linkedPtr,
		nonNilSlice(p.MerchantCategories), nonNilSlice(p.ServiceAreas), nonNilSlice(p.SupportedFulfillment),
		p.ReturnPolicy, p.CancellationPolicy, p.FulfillmentTerms, hoursJSON,
		p.HasCompleteProfile, p.HasValidLUD16, readiness,
		policyStatus, policyReason, r.cfg.FreeTierListingCap,
		p.CreatedAt, rawJSON,
	)
	return err
}

func (r *Reconciler) ReconcileWoTAssertion(ctx context.Context, ev nostr.Event, sourceRelay string) error {
	if len(r.cfg.BrainstormTrustedSigners) > 0 {
		authorHex := ev.PubKey.Hex()
		trusted := false
		for _, pk := range r.cfg.BrainstormTrustedSigners {
			if pk == authorHex {
				trusted = true
				break
			}
		}
		if !trusted {
			return fmt.Errorf("untrusted NIP-85 assertion signer %s", authorHex)
		}
	}

	a, err := domain.ParseWoTAssertion(ev, r.cfg.ConduitRootObserverPubkey)
	if err != nil {
		return err
	}
	rawJSON := marshalJSONStr(ev)

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO public.wot_assertions_cache (
			observer_pubkey, subject_pubkey, wot_rank, wot_score,
			followers_count, muter_count, reports_count, zap_sats_recd,
			source_relay, assertion_created_at, raw_event, fetched_at, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW(), NOW() + INTERVAL '6 hours')
		ON CONFLICT (observer_pubkey, subject_pubkey) DO UPDATE SET
			wot_rank = EXCLUDED.wot_rank,
			wot_score = EXCLUDED.wot_score,
			followers_count = EXCLUDED.followers_count,
			muter_count = EXCLUDED.muter_count,
			reports_count = EXCLUDED.reports_count,
			zap_sats_recd = EXCLUDED.zap_sats_recd,
			source_relay = EXCLUDED.source_relay,
			assertion_created_at = EXCLUDED.assertion_created_at,
			raw_event = EXCLUDED.raw_event,
			fetched_at = NOW(),
			expires_at = NOW() + INTERVAL '6 hours'
		WHERE EXCLUDED.assertion_created_at > public.wot_assertions_cache.assertion_created_at
		   OR (EXCLUDED.assertion_created_at = public.wot_assertions_cache.assertion_created_at
		       AND (EXCLUDED.raw_event->>'id') <= COALESCE(public.wot_assertions_cache.raw_event->>'id', ''))`,
		a.ObserverPubkey, a.SubjectPubkey, a.Rank, a.Score,
		a.Followers, a.Muters, a.Reports, a.ZapSatsRecd,
		sourceRelay, a.CreatedAt, rawJSON,
	)
	if err != nil {
		return err
	}

	// Project `public.profiles` from the authoritative `(observer_pubkey, subject_pubkey)` winner in
	// `wot_assertions_cache` inside the same transaction so replaying an older assertion from a different
	// trusted signer can never overwrite a newer winning assertion, while still repairing interrupted projections.
	if r.cfg.ConduitRootObserverPubkey == "" || a.ObserverPubkey == r.cfg.ConduitRootObserverPubkey {
		var winRank, winFollowers, winMuters, winReports int
		var winScore float64
		var winZaps int64
		var winRelay string
		if err := tx.QueryRow(ctx, `
			SELECT wot_rank, wot_score, followers_count, muter_count, reports_count, zap_sats_recd, source_relay
			FROM public.wot_assertions_cache
			WHERE observer_pubkey = $1 AND subject_pubkey = $2`,
			a.ObserverPubkey, a.SubjectPubkey,
		).Scan(&winRank, &winScore, &winFollowers, &winMuters, &winReports, &winZaps, &winRelay); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO public.profiles (
				pubkey, wot_observer_pubkey, wot_score, wot_rank,
				wot_followers_count, wot_muter_count, wot_reports_count,
				wot_zap_sats_recd, wot_source_relay, wot_updated_at, active_listing_cap
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW(), $10)
			ON CONFLICT (pubkey) DO UPDATE SET
				wot_observer_pubkey = EXCLUDED.wot_observer_pubkey,
				wot_score = EXCLUDED.wot_score,
				wot_rank = EXCLUDED.wot_rank,
				wot_followers_count = EXCLUDED.wot_followers_count,
				wot_muter_count = EXCLUDED.wot_muter_count,
				wot_reports_count = EXCLUDED.wot_reports_count,
				wot_zap_sats_recd = EXCLUDED.wot_zap_sats_recd,
				wot_source_relay = EXCLUDED.wot_source_relay,
				wot_updated_at = NOW()`,
			a.SubjectPubkey, a.ObserverPubkey, winScore, winRank,
			winFollowers, winMuters, winReports, winZaps,
			winRelay, r.cfg.FreeTierListingCap,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (r *Reconciler) ReconcileShippingOption(ctx context.Context, ev nostr.Event, originRelay string) error {
	so, err := domain.ParseShippingOption(ev)
	if err != nil {
		return err
	}
	if r.isTombstoned(ctx, so.Pubkey, so.EventID, so.Coordinate, so.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		so.Pubkey, r.cfg.FreeTierListingCap)

	rawJSON := marshalJSONStr(ev)
	constraintsJSON := marshalJSONStr(so.Constraints)

	_, err = r.db.Exec(ctx, `
		INSERT INTO public.shipping_options (
			coordinate, event_id, pubkey, d_tag, title, description, service,
			base_price_amount, base_price_currency, carrier, countries, regions,
			duration_min, duration_max, duration_unit, pickup_location, geohash,
			constraints_json, origin_relay, event_created_at, raw_event
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17,
			$18, $19, $20, $21
		)
		ON CONFLICT (pubkey, d_tag) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			title = EXCLUDED.title,
			description = EXCLUDED.description,
			service = EXCLUDED.service,
			base_price_amount = EXCLUDED.base_price_amount,
			base_price_currency = EXCLUDED.base_price_currency,
			carrier = EXCLUDED.carrier,
			countries = EXCLUDED.countries,
			regions = EXCLUDED.regions,
			duration_min = EXCLUDED.duration_min,
			duration_max = EXCLUDED.duration_max,
			duration_unit = EXCLUDED.duration_unit,
			pickup_location = EXCLUDED.pickup_location,
			geohash = EXCLUDED.geohash,
			constraints_json = EXCLUDED.constraints_json,
			origin_relay = EXCLUDED.origin_relay,
			event_created_at = EXCLUDED.event_created_at,
			raw_event = EXCLUDED.raw_event,
			updated_at = NOW()
		WHERE EXCLUDED.event_created_at > public.shipping_options.event_created_at
		   OR (EXCLUDED.event_created_at = public.shipping_options.event_created_at AND EXCLUDED.event_id < public.shipping_options.event_id)`,
		so.Coordinate, so.EventID, so.Pubkey, so.DTag, so.Title, so.Description, so.Service,
		so.BasePriceAmount, so.BasePriceCurrency, so.Carrier, nonNilSlice(so.Countries), nonNilSlice(so.Regions),
		so.DurationMin, so.DurationMax, nullableStr(so.DurationUnit), so.PickupLocation, so.Geohash,
		constraintsJSON, originRelay, so.CreatedAt, rawJSON,
	)
	if err != nil {
		return err
	}

	// Mark merchant profile as having published shipping/pickup policies and backfill dependent physical listings
	r.refreshMerchantShippingDerivedState(ctx, so.Pubkey)

	return nil
}

func (r *Reconciler) refreshMerchantShippingDerivedState(ctx context.Context, merchantPubkey string) {
	if r == nil || r.db == nil || merchantPubkey == "" {
		return
	}
	_, _ = r.db.Exec(ctx, `
		UPDATE public.profiles p
		SET has_shipping_or_pickup = (
		        EXISTS (SELECT 1 FROM public.shipping_options s WHERE s.pubkey = p.pubkey)
		        OR cardinality(p.supported_fulfillment) > 0
		    ),
		    service_areas = COALESCE((
		        SELECT array_agg(DISTINCT area ORDER BY area)
		        FROM (
		            SELECT unnest(p.service_areas) AS area
		            UNION
		            SELECT unnest(s.countries) AS area
		            FROM public.shipping_options s
		            WHERE s.pubkey = p.pubkey
		        ) combined
		        WHERE area <> ''
		    ), '{}'::text[]),
		    readiness_score = LEAST(1.0,
		        (CASE WHEN p.has_complete_profile THEN 0.4 ELSE 0.0 END) +
		        (CASE WHEN p.has_valid_lud16 THEN 0.3 ELSE 0.0 END) +
		        (CASE WHEN EXISTS (SELECT 1 FROM public.shipping_options s WHERE s.pubkey = p.pubkey) OR cardinality(p.supported_fulfillment) > 0 THEN 0.3 ELSE 0.0 END)
		    )
		WHERE p.pubkey = $1`, merchantPubkey)

	_, _ = r.db.Exec(ctx, `
		UPDATE public.marketplace_listings ml
		SET shippable_countries = CASE
		        WHEN NOT EXISTS (
		            SELECT 1
		            FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		            JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		        ) THEN ARRAY['__NONE__']::text[]
		        WHEN EXISTS (
		            SELECT 1
		            FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		            JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		            WHERE so.service <> 'pickup' AND cardinality(so.countries) = 0
		        ) THEN ARRAY['*']::text[]
		        ELSE COALESCE(
		            (SELECT array_agg(DISTINCT c ORDER BY c)
		             FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		             JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		             CROSS JOIN LATERAL unnest(so.countries) AS c),
		            CASE
		                WHEN EXISTS (
		                    SELECT 1
		                    FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		                    JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		                    WHERE so.service = 'pickup'
		                ) THEN '{}'::text[]
		                ELSE ARRAY['__NONE__']::text[]
		            END
		        )
		    END,
		    shippable_regions = COALESCE((
		        SELECT array_agg(DISTINCT rg ORDER BY rg)
		        FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		        JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		        CROSS JOIN LATERAL unnest(so.regions) AS rg
		    ), '{}'::text[]),
		    supports_pickup = EXISTS (
		        SELECT 1
		        FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		        JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		        WHERE so.service = 'pickup'
		    ),
		    has_valid_fulfillment = (
		        (ml.weight_value IS NOT NULL OR COALESCE(btrim(ml.dimensions), '') <> '')
		        AND (
		            COALESCE(btrim(ml.location), '') <> ''
		            OR EXISTS (
		                SELECT 1
		                FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		                JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		            )
		        )
		    ),
		    readiness_score = LEAST(1.0,
		        0.25 +
		        (CASE WHEN ml.has_images THEN 0.30 ELSE 0.0 END) +
		        (CASE WHEN ml.has_valid_variants THEN 0.15 ELSE 0.0 END) +
		        (CASE WHEN (
		            (ml.weight_value IS NOT NULL OR COALESCE(btrim(ml.dimensions), '') <> '')
		            AND (
		                COALESCE(btrim(ml.location), '') <> ''
		                OR EXISTS (
		                    SELECT 1
		                    FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		                    JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		                )
		            )
		        ) THEN 0.30 ELSE 0.0 END)
		    )
		WHERE ml.pubkey = $1
		  AND ml.product_format = 'physical'
		  AND CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array'
		           THEN jsonb_array_length(ml.shipping_option_refs) > 0
		           ELSE FALSE END`, merchantPubkey)
}

func (r *Reconciler) ReconcileListing(ctx context.Context, ev nostr.Event, originRelay string) error {
	pl, err := domain.ParseProductListing(ev)
	if err != nil {
		return err
	}
	if r.isTombstoned(ctx, pl.Pubkey, pl.EventID, pl.Coordinate, pl.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		pl.Pubkey, r.cfg.FreeTierListingCap)

	// Resolve shippable countries & pickup support from referenced kind:30406 shipping options
	var shipCountries, shipRegions []string
	var supportsPickup bool
	hasValidFulfillment := pl.HasValidFulfillment

	if pl.ProductFormat == "digital" {
		shipCountries = []string{"*"}
	} else if len(pl.ShippingRefs) > 0 {
		coords := make([]string, 0, len(pl.ShippingRefs))
		for _, ref := range pl.ShippingRefs {
			coords = append(coords, ref.Coordinate)
		}
		var matchedOptions int
		var hasUnrestrictedDelivery bool
		rows, qErr := r.db.Query(ctx, `
			SELECT service, countries, regions
			FROM public.shipping_options
			WHERE coordinate = ANY($1)`, coords)
		if qErr == nil {
			for rows.Next() {
				var svc string
				var cs, rs []string
				if rows.Scan(&svc, &cs, &rs) == nil {
					matchedOptions++
					if svc == "pickup" {
						supportsPickup = true
					} else if len(cs) == 0 {
						hasUnrestrictedDelivery = true
					}
					for _, c := range cs {
						shipCountries = appendUnique(shipCountries, c)
					}
					for _, rg := range rs {
						shipRegions = appendUnique(shipRegions, rg)
					}
				}
			}
			rows.Close()
		}
		if hasUnrestrictedDelivery {
			shipCountries = []string{"*"}
		} else if matchedOptions == 0 {
			// Distinguish unresolved/deleted shipping_option references from unrestricted worldwide delivery
			shipCountries = []string{"__NONE__"}
		} else if len(shipCountries) == 0 && supportsPickup {
			// Countryless pickup-only option: leave shippable_countries empty (same as location-based pickup
			// listings) rather than snapshotting mutable profile service_areas or emitting '*'.
			shipCountries = nil
		}

		hasSizeOrWeight := pl.WeightValue != nil || strings.TrimSpace(pl.Dimensions) != ""
		hasResolvedShippingOrLocation := strings.TrimSpace(pl.Location) != "" || matchedOptions > 0
		hasValidFulfillment = hasSizeOrWeight && hasResolvedShippingOrLocation
	}

	readinessScore := 0.25
	if pl.HasImages {
		readinessScore += 0.30
	}
	if pl.HasValidVariants {
		readinessScore += 0.15
	}
	if hasValidFulfillment {
		readinessScore += 0.30
	}
	if readinessScore > 1.0 {
		readinessScore = 1.0
	}

	imgs := pl.Images
	if imgs == nil {
		imgs = []domain.ProductImage{}
	}
	shipRefs := pl.ShippingRefs
	if shipRefs == nil {
		shipRefs = []domain.ShippingRef{}
	}
	rawJSON := marshalJSONStr(ev)
	imagesJSON := marshalJSONStr(imgs)
	specsJSON := marshalJSONStr(pl.Specs)
	shipRefsJSON := marshalJSONStr(shipRefs)
	policyStatus, policyReason := r.evaluatePolicy(pl.Title, pl.Summary, pl.Content)

	_, err = r.db.Exec(ctx, `
		INSERT INTO public.marketplace_listings (
			coordinate, event_id, pubkey, d_tag, title, summary, content,
			product_type, product_format, parent_coordinate, collection_coordinates,
			visibility, status, stock, price_amount, price_currency, price_frequency,
			images, image_urls, specs, weight_value, weight_unit, dimensions,
			location, geohash, categories, shipping_option_refs,
			shippable_countries, shippable_regions, supports_pickup,
			has_images, has_valid_variants, has_valid_fulfillment, readiness_score,
			policy_status, policy_reason, origin_relay, reconciled_at, event_created_at, raw_event
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14, $15, $16, $17,
			$18, $19, $20, $21, $22, $23,
			$24, $25, $26, $27,
			$28, $29, $30,
			$31, $32, $33, $34,
			$35, $36, $37, NOW(), $38, $39
		)
		ON CONFLICT (pubkey, d_tag) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			title = EXCLUDED.title,
			summary = EXCLUDED.summary,
			content = EXCLUDED.content,
			product_type = EXCLUDED.product_type,
			product_format = EXCLUDED.product_format,
			parent_coordinate = EXCLUDED.parent_coordinate,
			collection_coordinates = EXCLUDED.collection_coordinates,
			visibility = EXCLUDED.visibility,
			status = EXCLUDED.status,
			stock = EXCLUDED.stock,
			price_amount = EXCLUDED.price_amount,
			price_currency = EXCLUDED.price_currency,
			price_frequency = EXCLUDED.price_frequency,
			images = EXCLUDED.images,
			image_urls = EXCLUDED.image_urls,
			specs = EXCLUDED.specs,
			weight_value = EXCLUDED.weight_value,
			weight_unit = EXCLUDED.weight_unit,
			dimensions = EXCLUDED.dimensions,
			location = EXCLUDED.location,
			geohash = EXCLUDED.geohash,
			categories = EXCLUDED.categories,
			shipping_option_refs = EXCLUDED.shipping_option_refs,
			shippable_countries = EXCLUDED.shippable_countries,
			shippable_regions = EXCLUDED.shippable_regions,
			supports_pickup = EXCLUDED.supports_pickup,
			has_images = EXCLUDED.has_images,
			has_valid_variants = EXCLUDED.has_valid_variants,
			has_valid_fulfillment = EXCLUDED.has_valid_fulfillment,
			readiness_score = EXCLUDED.readiness_score,
			policy_status = CASE WHEN public.marketplace_listings.policy_status = 'blocked' THEN 'blocked' ELSE EXCLUDED.policy_status END,
			policy_reason = COALESCE(public.marketplace_listings.policy_reason, EXCLUDED.policy_reason),
			origin_relay = EXCLUDED.origin_relay,
			reconciled_at = NOW(),
			event_created_at = EXCLUDED.event_created_at,
			raw_event = EXCLUDED.raw_event
		WHERE EXCLUDED.event_created_at > public.marketplace_listings.event_created_at
		   OR (EXCLUDED.event_created_at = public.marketplace_listings.event_created_at AND EXCLUDED.event_id < public.marketplace_listings.event_id)`,
		pl.Coordinate, pl.EventID, pl.Pubkey, pl.DTag, pl.Title, nullableStr(pl.Summary), pl.Content,
		pl.ProductType, pl.ProductFormat, nullableStr(pl.ParentCoordinate), nonNilSlice(pl.CollectionCoordinates),
		pl.Visibility, pl.Status, pl.Stock, pl.PriceAmount, pl.PriceCurrency, nullableStr(pl.PriceFrequency),
		imagesJSON, nonNilSlice(pl.ImageURLs), specsJSON, pl.WeightValue, nullableStr(pl.WeightUnit), nullableStr(pl.Dimensions),
		nullableStr(pl.Location), nullableStr(pl.Geohash), nonNilSlice(pl.Categories), shipRefsJSON,
		nonNilSlice(shipCountries), nonNilSlice(shipRegions), supportsPickup,
		pl.HasImages, pl.HasValidVariants, hasValidFulfillment, readinessScore,
		policyStatus, policyReason, originRelay, pl.CreatedAt, rawJSON,
	)
	return err
}

func (r *Reconciler) ReconcileCalendarOccurrence(ctx context.Context, ev nostr.Event) error {
	occ, err := domain.ParseCalendarOccurrence(ev)
	if err != nil {
		return err
	}
	if r.isTombstoned(ctx, occ.OrganizerPubkey, occ.EventID, occ.Coordinate, occ.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		occ.OrganizerPubkey, r.cfg.FreeTierListingCap)

	rawJSON := marshalJSONStr(ev)
	_, err = r.db.Exec(ctx, `
		INSERT INTO public.calendar_occurrences (
			coordinate, event_id, organizer_pubkey, kind, d_tag, title, summary, description,
			start_ts, end_ts, timezone, location, geohash, status, member_coordinates,
			event_created_at, raw_event
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
		ON CONFLICT (kind, organizer_pubkey, d_tag) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			title = EXCLUDED.title,
			summary = EXCLUDED.summary,
			description = EXCLUDED.description,
			start_ts = EXCLUDED.start_ts,
			end_ts = EXCLUDED.end_ts,
			timezone = EXCLUDED.timezone,
			location = EXCLUDED.location,
			geohash = EXCLUDED.geohash,
			status = EXCLUDED.status,
			member_coordinates = EXCLUDED.member_coordinates,
			event_created_at = EXCLUDED.event_created_at,
			raw_event = EXCLUDED.raw_event,
			updated_at = NOW()
		WHERE EXCLUDED.event_created_at > public.calendar_occurrences.event_created_at
		   OR (EXCLUDED.event_created_at = public.calendar_occurrences.event_created_at AND EXCLUDED.event_id < public.calendar_occurrences.event_id)`,
		occ.Coordinate, occ.EventID, occ.OrganizerPubkey, occ.Kind, occ.DTag, occ.Title,
		nullableStr(occ.Summary), occ.Description, occ.StartTS, occ.EndTS,
		nullableStr(occ.Timezone), occ.Location, nullableStr(occ.Geohash),
		occ.Status, nonNilSlice(occ.MemberCoordinates), occ.CreatedAt, rawJSON,
	)
	if err != nil {
		return err
	}

	// Re-verify any booths referencing this occurrence via deterministic terms_hash!
	return r.refreshBoothTermsForOccurrence(ctx, occ.Coordinate)
}

func (r *Reconciler) ReconcileEventMarket(ctx context.Context, ev nostr.Event) error {
	em, err := domain.ParseEventMarket(ev)
	if err != nil {
		return err
	}
	if r.isTombstoned(ctx, em.OrganizerPubkey, em.EventID, em.Coordinate, em.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		em.OrganizerPubkey, r.cfg.FreeTierListingCap)

	admitted := em.AdmittedMerchants
	if admitted == nil {
		admitted = []domain.AdmittedMerchant{}
	}
	rawJSON := marshalJSONStr(ev)
	admittedJSON := marshalJSONStr(admitted)
	policyStatus, _ := r.evaluatePolicy(em.Title, em.Description)

	_, err = r.db.Exec(ctx, `
		INSERT INTO public.event_markets (
			coordinate, event_id, organizer_pubkey, d_tag, title, description, status,
			schedule_coordinate, collection_mode, collection_policy, collection_rate_bps,
			collection_terms, admitted_merchants, admitted_pubkeys, policy_status,
			event_created_at, raw_event
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
		ON CONFLICT (organizer_pubkey, d_tag) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			title = EXCLUDED.title,
			description = EXCLUDED.description,
			status = EXCLUDED.status,
			schedule_coordinate = EXCLUDED.schedule_coordinate,
			collection_mode = EXCLUDED.collection_mode,
			collection_policy = EXCLUDED.collection_policy,
			collection_rate_bps = EXCLUDED.collection_rate_bps,
			collection_terms = EXCLUDED.collection_terms,
			admitted_merchants = EXCLUDED.admitted_merchants,
			admitted_pubkeys = EXCLUDED.admitted_pubkeys,
			policy_status = CASE WHEN public.event_markets.policy_status = 'blocked' THEN 'blocked' ELSE EXCLUDED.policy_status END,
			event_created_at = EXCLUDED.event_created_at,
			raw_event = EXCLUDED.raw_event,
			updated_at = NOW()
		WHERE EXCLUDED.event_created_at > public.event_markets.event_created_at
		   OR (EXCLUDED.event_created_at = public.event_markets.event_created_at AND EXCLUDED.event_id < public.event_markets.event_id)`,
		em.Coordinate, em.EventID, em.OrganizerPubkey, em.DTag, em.Title, em.Description, em.Status,
		em.ScheduleCoordinate, em.CollectionMode, em.CollectionPolicy, em.CollectionRateBPS,
		em.CollectionTerms, admittedJSON, nonNilSlice(em.AdmittedPubkeys), policyStatus,
		em.CreatedAt, rawJSON,
	)
	if err != nil {
		return err
	}

	return r.refreshBoothTermsForMarket(ctx, em.Coordinate)
}

func (r *Reconciler) ReconcileMerchantBooth(ctx context.Context, ev nostr.Event) error {
	mb, err := domain.ParseMerchantBooth(ev)
	if err != nil {
		return err
	}
	if r.isTombstoned(ctx, mb.MerchantPubkey, mb.EventID, mb.Coordinate, mb.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		mb.MerchantPubkey, r.cfg.FreeTierListingCap)

	termsValid := r.verifyBoothTermsAgainstDB(ctx, mb.MarketCoordinate, mb.OccurrenceCoordinate, mb.TermsHash)
	rawJSON := marshalJSONStr(ev)

	var updated bool
	err = r.db.QueryRow(ctx, `
		INSERT INTO public.merchant_booths (
			coordinate, event_id, merchant_pubkey, d_tag, market_coordinate,
			occurrence_coordinate, occurrence_event_id, terms_hash, terms_valid,
			status, handoff_mode, pickup_label, collection_mode, collection_policy,
			collection_rate_bps, collection_terms, event_created_at, raw_event
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
		ON CONFLICT (merchant_pubkey, d_tag) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			market_coordinate = EXCLUDED.market_coordinate,
			occurrence_coordinate = EXCLUDED.occurrence_coordinate,
			occurrence_event_id = EXCLUDED.occurrence_event_id,
			terms_hash = EXCLUDED.terms_hash,
			terms_valid = EXCLUDED.terms_valid,
			status = EXCLUDED.status,
			handoff_mode = EXCLUDED.handoff_mode,
			pickup_label = EXCLUDED.pickup_label,
			collection_mode = EXCLUDED.collection_mode,
			collection_policy = EXCLUDED.collection_policy,
			collection_rate_bps = EXCLUDED.collection_rate_bps,
			collection_terms = EXCLUDED.collection_terms,
			event_created_at = EXCLUDED.event_created_at,
			raw_event = EXCLUDED.raw_event,
			updated_at = NOW()
		WHERE EXCLUDED.event_created_at > public.merchant_booths.event_created_at
		   OR (EXCLUDED.event_created_at = public.merchant_booths.event_created_at AND EXCLUDED.event_id < public.merchant_booths.event_id)
		RETURNING TRUE`,
		mb.Coordinate, mb.EventID, mb.MerchantPubkey, mb.DTag, mb.MarketCoordinate,
		mb.OccurrenceCoordinate, nullableStr(mb.OccurrenceEventID), mb.TermsHash, termsValid,
		mb.Status, nullableStr(mb.HandoffMode), nullableStr(mb.PickupLabel),
		nullableStr(mb.CollectionMode), nullableStr(mb.CollectionPolicy),
		mb.CollectionRateBPS, nullableStr(mb.CollectionTerms), mb.CreatedAt, rawJSON,
	).Scan(&updated)
	if err != nil || !updated {
		return nil
	}

	// Atomically replace offer SKUs for this booth revision
	_, _ = r.db.Exec(ctx, `DELETE FROM public.booth_offers WHERE booth_coordinate = $1`, mb.Coordinate)
	for _, off := range mb.Offers {
		_, _ = r.db.Exec(ctx, `
			INSERT INTO public.booth_offers (
				booth_coordinate, product_coordinate, market_coordinate,
				occurrence_coordinate, merchant_pubkey, quantity,
				override_price_amount, override_price_currency, override_price_frequency
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (booth_coordinate, product_coordinate) DO UPDATE SET
				quantity = EXCLUDED.quantity,
				override_price_amount = EXCLUDED.override_price_amount,
				override_price_currency = EXCLUDED.override_price_currency,
				override_price_frequency = EXCLUDED.override_price_frequency,
				updated_at = NOW()`,
			mb.Coordinate, off.ProductCoordinate, mb.MarketCoordinate,
			mb.OccurrenceCoordinate, mb.MerchantPubkey, off.Quantity,
			off.OverridePriceAmount, nullableStr(off.OverridePriceCurrency), nullableStr(off.OverridePriceFrequency),
		)
	}
	return nil
}

func (r *Reconciler) verifyBoothTermsAgainstDB(ctx context.Context, marketCoord, occCoord, boothHash string) bool {
	var startTS, endTS int64
	var location, colMode, colPolicy string
	var rateBPS int
	err := r.db.QueryRow(ctx, `
		SELECT COALESCE(o.start_ts, 0), COALESCE(o.end_ts, 0), o.location,
		       m.collection_mode, m.collection_policy, m.collection_rate_bps
		FROM public.event_markets m
		JOIN public.calendar_occurrences o ON o.coordinate = $2
		WHERE m.coordinate = $1`, marketCoord, occCoord).
		Scan(&startTS, &endTS, &location, &colMode, &colPolicy, &rateBPS)
	if err != nil {
		// Market or occurrence hasn't arrived yet; keep optimistic TRUE until both exist and re-verify on arrival.
		return true
	}
	expected := domain.ComputeEventTermsHash(startTS, endTS, location, colMode, colPolicy, rateBPS)
	return expected == strings.ToLower(boothHash)
}

func (r *Reconciler) refreshBoothTermsForOccurrence(ctx context.Context, occCoord string) error {
	rows, err := r.db.Query(ctx, `
		SELECT coordinate, market_coordinate, terms_hash
		FROM public.merchant_booths
		WHERE occurrence_coordinate = $1`, occCoord)
	if err != nil {
		return err
	}
	defer rows.Close()

	type item struct{ coord, mkt, hash string }
	var booths []item
	for rows.Next() {
		var it item
		if rows.Scan(&it.coord, &it.mkt, &it.hash) == nil {
			booths = append(booths, it)
		}
	}
	for _, b := range booths {
		valid := r.verifyBoothTermsAgainstDB(ctx, b.mkt, occCoord, b.hash)
		_, _ = r.db.Exec(ctx, `UPDATE public.merchant_booths SET terms_valid = $2, updated_at = NOW() WHERE coordinate = $1`, b.coord, valid)
	}
	return nil
}

func (r *Reconciler) refreshBoothTermsForMarket(ctx context.Context, marketCoord string) error {
	rows, err := r.db.Query(ctx, `
		SELECT coordinate, occurrence_coordinate, terms_hash
		FROM public.merchant_booths
		WHERE market_coordinate = $1`, marketCoord)
	if err != nil {
		return err
	}
	defer rows.Close()

	type item struct{ coord, occ, hash string }
	var booths []item
	for rows.Next() {
		var it item
		if rows.Scan(&it.coord, &it.occ, &it.hash) == nil {
			booths = append(booths, it)
		}
	}
	for _, b := range booths {
		valid := r.verifyBoothTermsAgainstDB(ctx, marketCoord, b.occ, b.hash)
		_, _ = r.db.Exec(ctx, `UPDATE public.merchant_booths SET terms_valid = $2, updated_at = NOW() WHERE coordinate = $1`, b.coord, valid)
	}
	return nil
}

func (r *Reconciler) ReconcileLabel(ctx context.Context, ev nostr.Event, relayed bool) error {
	var namespace, label, targetPK, targetCoord string
	namespace = "conduit.store"
	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "L":
			if ns := strings.TrimSpace(tag[1]); ns != "" && len(ns) <= 64 {
				namespace = ns
			}
		case "l":
			label = strings.ToLower(strings.TrimSpace(tag[1]))
			if len(tag) >= 3 {
				if ns := strings.TrimSpace(tag[2]); ns != "" && len(ns) <= 64 {
					namespace = ns
				}
			}
		case "p":
			if nostr.IsValid32ByteHex(tag[1]) {
				targetPK = strings.ToLower(tag[1])
			}
		case "a":
			targetCoord = strings.TrimSpace(tag[1])
		}
	}
	if label == "" || len(label) > 64 || (targetPK == "" && targetCoord == "") {
		return nil
	}
	if pStatus, _ := r.evaluatePolicy(label, namespace); pStatus == "blocked" {
		return nil
	}
	if r.db != nil {
		var authorPolicy string
		if r.db.QueryRow(ctx, `SELECT policy_status FROM public.profiles WHERE pubkey = $1`, ev.PubKey.Hex()).Scan(&authorPolicy) == nil && authorPolicy == "blocked" {
			return nil
		}
	}

	rawJSON := marshalJSONStr(ev)
	_, err := r.db.Exec(ctx, `
		INSERT INTO public.entity_tags (
			event_id, author_pubkey, namespace, label, target_pubkey, target_coordinate,
			relayed_to_brainstorm, event_created_at, raw_event
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (event_id) DO NOTHING`,
		ev.ID.Hex(), ev.PubKey.Hex(), namespace, label,
		nullableStr(targetPK), nullableStr(targetCoord), relayed, int64(ev.CreatedAt), rawJSON,
	)
	if err == nil && targetPK != "" {
		_, _ = r.db.Exec(ctx, `
			UPDATE public.profiles
			SET brainstorm_tags = (
				SELECT array_agg(DISTINCT t ORDER BY t)
				FROM unnest(array_append(brainstorm_tags, $2)) AS t
			)
			WHERE pubkey = $1
			  AND (cardinality(brainstorm_tags) < 50 OR $2 = ANY(brainstorm_tags))`, targetPK, label)
	}
	return err
}

func (r *Reconciler) ReconcileFollows(ctx context.Context, ev nostr.Event) error {
	follower := ev.PubKey.Hex()
	ts := int64(ev.CreatedAt)
	_, _ = r.db.Exec(ctx, `DELETE FROM public.user_follows WHERE follower_pubkey = $1 AND event_created_at <= $2`, follower, ts)
	for _, tag := range ev.Tags {
		if len(tag) >= 2 && tag[0] == "p" && nostr.IsValid32ByteHex(tag[1]) {
			_, _ = r.db.Exec(ctx, `
				INSERT INTO public.user_follows (follower_pubkey, followed_pubkey, event_created_at)
				VALUES ($1, $2, $3)
				ON CONFLICT (follower_pubkey, followed_pubkey) DO UPDATE SET event_created_at = EXCLUDED.event_created_at`,
				follower, strings.ToLower(tag[1]), ts)
		}
	}
	return nil
}

func (r *Reconciler) ReconcileSocialSignal(ctx context.Context, ev nostr.Event) error {
	var target string
	if aTag := ev.Tags.Find("a"); len(aTag) >= 2 {
		target = aTag[1]
	} else if pTag := ev.Tags.Find("p"); len(pTag) >= 2 {
		target = strings.ToLower(pTag[1])
	}
	if target == "" {
		return nil
	}

	var likes, comments, zaps int
	switch ev.Kind {
	case domain.KindReaction:
		likes = 1
	case domain.KindComment:
		comments = 1
	case domain.KindZapReceipt:
		// Require basic NIP-57 structure (`bolt11` + signed `description` zap request)
		if ev.Tags.Find("bolt11") == nil || ev.Tags.Find("description") == nil {
			return nil
		}
		zaps = 1
	}

	_, err := r.db.Exec(ctx, `
		INSERT INTO public.social_signals (target_key, likes_count, comments_count, zaps_count, recent_activity_at, updated_at)
		VALUES ($1, $2, $3, $4, NOW(), NOW())
		ON CONFLICT (target_key) DO UPDATE SET
			likes_count = public.social_signals.likes_count + EXCLUDED.likes_count,
			comments_count = public.social_signals.comments_count + EXCLUDED.comments_count,
			zaps_count = public.social_signals.zaps_count + EXCLUDED.zaps_count,
			recent_activity_at = NOW(),
			updated_at = NOW()`,
		target, likes, comments, zaps)
	return err
}

func nullableStr(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func appendUnique(slice []string, val string) []string {
	for _, existing := range slice {
		if existing == val {
			return slice
		}
	}
	return append(slice, val)
}

// marshalJSONStr returns a string rather than []byte so pgx in QueryExecModeSimpleProtocol
// (required for Supabase Supavisor :6543 transaction pooling) sends text JSON instead of bytea.
func marshalJSONStr(v any) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}
