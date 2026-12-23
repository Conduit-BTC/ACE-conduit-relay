package reconcile

import (
	"context"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

func (r *Reconciler) ReconcileCalendarOccurrence(ctx context.Context, ev nostr.Event) error {
	occ, err := domain.ParseCalendarOccurrence(ev)
	if err != nil {
		return err
	}
	if r.IsTombstoned(ctx, occ.OrganizerPubkey, occ.EventID, occ.Coordinate, occ.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		occ.OrganizerPubkey, r.cfg.FreeTierListingCap)

	rawJSON := marshalJSONStr(ev)
	_, err = r.db.Exec(ctx, `
		INSERT INTO public.calendar_occurrences (
			coordinate, event_id, organizer_pubkey, kind, d_tag, title, summary, description,
			start_ts, end_ts, timezone, location, geohash, status, member_coordinates,
			event_created_at, raw_event, start_date, end_date
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
		ON CONFLICT (kind, organizer_pubkey, d_tag) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			title = EXCLUDED.title,
			summary = EXCLUDED.summary,
			description = EXCLUDED.description,
			start_ts = EXCLUDED.start_ts,
			end_ts = EXCLUDED.end_ts,
			start_date = EXCLUDED.start_date,
			end_date = EXCLUDED.end_date,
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
		nullableStr(occ.StartDate), nullableStr(occ.EndDate),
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
	if r.IsTombstoned(ctx, em.OrganizerPubkey, em.EventID, em.Coordinate, em.CreatedAt) {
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
	if r.IsTombstoned(ctx, mb.MerchantPubkey, mb.EventID, mb.Coordinate, mb.CreatedAt) {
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
	var startDate, endDate, location, colMode, colPolicy string
	var rateBPS, locationCount int
	err := r.db.QueryRow(ctx, `
		SELECT COALESCE(o.start_ts, 0), COALESCE(o.end_ts, 0),
		       COALESCE(o.start_date, ''), COALESCE(o.end_date, ''), o.location,
		       (SELECT COUNT(*) FROM jsonb_array_elements(o.raw_event->'tags') t WHERE t->>0 = 'location'),
		       m.collection_mode, m.collection_policy, m.collection_rate_bps
		FROM public.event_markets m
		JOIN public.calendar_occurrences o ON o.coordinate = $2
		WHERE m.coordinate = $1`, marketCoord, occCoord).
		Scan(&startTS, &endTS, &startDate, &endDate, &location, &locationCount, &colMode, &colPolicy, &rateBPS)
	if err != nil {
		// Market or occurrence hasn't arrived yet; keep optimistic TRUE until both exist and re-verify on arrival.
		return true
	}
	if locationCount > 1 {
		return false
	}
	expected := domain.ComputeEventTermsHash(startTS, endTS, location, colMode, colPolicy, rateBPS)
	if startDate != "" {
		expected = domain.ComputeAllDayEventTermsHash(startDate, endDate, location, colMode, colPolicy, rateBPS)
	}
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
