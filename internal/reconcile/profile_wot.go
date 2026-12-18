package reconcile

import (
	"context"
	"fmt"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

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
			merchant_categories, service_areas, declared_service_areas, supported_fulfillment,
			return_policy, cancellation_policy, fulfillment_terms, opening_hours,
			has_complete_profile, has_valid_lud16, readiness_score,
			policy_status, policy_reason, active_listing_cap,
			kind0_created_at, raw_kind0_event
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			$9, $10, $11, $12,
			$13, $14, $14, $15,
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
			declared_service_areas = CASE WHEN cardinality(EXCLUDED.declared_service_areas) > 0 THEN EXCLUDED.declared_service_areas ELSE public.profiles.declared_service_areas END,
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
		policyStatus, policyReason, r.cfg.JourneymanTierListingCap,
		p.CreatedAt, rawJSON,
	)
	if err != nil {
		return err
	}

	// service_areas = declared profile areas plus countries from current shipping policies (rebuilt, never accumulated).
	_, err = r.db.Exec(ctx, `
		UPDATE public.profiles p
		SET service_areas = COALESCE((
		        SELECT array_agg(DISTINCT area ORDER BY area)
		        FROM (
		            SELECT unnest(p.declared_service_areas) AS area
		            UNION
		            SELECT unnest(s.countries) AS area
		            FROM public.shipping_options s
		            WHERE s.pubkey = p.pubkey
		              AND COALESCE(s.constraints_json->>'destination_scope', '') NOT IN ('worldwide', 'international_only', 'unresolved')
		        ) combined
		        WHERE area <> ''
		    ), '{}'::text[])
		WHERE p.pubkey = $1`, p.Pubkey)
	return err
}

func (r *Reconciler) ReconcileWoTAssertion(ctx context.Context, ev nostr.Event, sourceRelay string) error {
	if !r.IsTrustedAssertionSigner(ev) {
		return fmt.Errorf("%w: untrusted NIP-85 assertion signer %s", ErrPermanentRejection, ev.PubKey.Hex())
	}

	a, err := domain.ParseWoTAssertion(ev, r.cfg.ConduitRootObserverPubkey)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPermanentRejection, err)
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
			winRelay, r.cfg.JourneymanTierListingCap,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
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
