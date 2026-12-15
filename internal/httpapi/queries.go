package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
)

// ============================================================================
// Shared Foundation SQL Hydration Helpers
// ============================================================================

func (d *Dependencies) queryWeightedProducts(ctx context.Context, country string, minWoT float64, limit int) []map[string]any {
	if d.DB == nil {
		return []map[string]any{}
	}
	snap, _ := d.Rules.Snapshot()
	pl := snap.Placement
	wotW := pl.WoTWeight
	readyW := pl.ReadinessWeight
	if wotW <= 0 && readyW <= 0 {
		wotW, readyW = 0.60, 0.40
	}
	tierBoosts := make(map[string]float64, len(snap.Tiers))
	for k, ts := range snap.Tiers {
		if ts.PlacementBoostMultiplier > 1.0 {
			tierBoosts[strings.ToLower(k)] = ts.PlacementBoostMultiplier
		}
	}
	tierBoostsBytes, _ := json.Marshal(tierBoosts)
	tierBoostsJSON := string(tierBoostsBytes)

	rows, err := d.DB.Query(ctx, `
		SELECT ml.coordinate, ml.event_id, ml.pubkey, ml.d_tag, ml.title, ml.summary,
		       ml.price_amount, ml.price_currency, ml.image_urls,
		       ml.product_shopping_ready, p.merchant_shopping_ready,
		       COALESCE(p.display_name, p.name, ''), p.wot_score
		FROM public.marketplace_listings ml
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE `+db.EligibleListingWhereSQL("$1", "$2")+`
		ORDER BY
		  CASE WHEN $6 THEN (p.merchant_shopping_ready AND ml.product_shopping_ready) ELSE TRUE END DESC,
		  (-LN(GREATEST(RANDOM(), 0.000001)) / GREATEST((p.wot_score * $4 + ml.readiness_score * $5) *
		    CASE
		      WHEN $7 AND p.subscription_tier <> 'free' AND (p.subscription_expires_at IS NULL OR p.subscription_expires_at > NOW()) THEN
		        GREATEST(
		          COALESCE(
		            (SELECT MAX(se.placement_boost)::float8
		             FROM public.subscriber_entitlements se
		             WHERE se.pubkey = p.pubkey
		               AND se.status = 'active'
		               AND se.starts_at <= NOW()
		               AND se.expires_at > NOW()),
		            ($8::jsonb ->> lower(p.subscription_tier))::float8,
		            1.0
		          ),
		          1.0
		        )
		      ELSE 1.0
		    END, 0.05)) ASC
		LIMIT $3`, minWoT, country, limit, wotW, readyW, pl.PrioritizeShoppingReady, pl.EnableSubscriberPlacementBoost, tierBoostsJSON)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	return scanProductCards(rows)
}

func (d *Dependencies) queryLocalFormatMatchedProducts(
	ctx context.Context,
	query string,
	category string,
	productFormat string,
	country string,
	minWoT float64,
	limit int,
) []map[string]any {
	if d.DB == nil {
		return []map[string]any{}
	}
	q := security.SanitizeSearchQuery(query, 256)
	qLike := security.EscapeILIKE(q)
	rows, err := d.DB.Query(ctx, `
		SELECT ml.coordinate, ml.event_id, ml.pubkey, ml.d_tag, ml.title, ml.summary,
		       ml.price_amount, ml.price_currency, ml.image_urls,
		       ml.product_shopping_ready, p.merchant_shopping_ready,
		       COALESCE(p.display_name, p.name, ''), p.wot_score
		FROM public.marketplace_listings ml
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE `+db.EligibleListingWhereSQL("$1", "$4")+`
		  AND ($2 = '' OR ml.search_tsv @@ websearch_to_tsquery('english', $2) OR ml.title ILIKE '%' || $6 || '%' ESCAPE '\')
		  AND ($3 = '' OR $3 = ANY(ml.categories))
		  AND ($7 = '' OR ml.product_format = $7)
		ORDER BY
		  (p.merchant_shopping_ready AND ml.product_shopping_ready) DESC,
		  p.wot_score DESC,
		  ml.event_created_at DESC
		LIMIT $5`, minWoT, q, category, country, limit, qLike, productFormat)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	return scanProductCards(rows)
}

func (d *Dependencies) queryWeightedMerchants(ctx context.Context, country string, minWoT float64, limit int) []map[string]any {
	if d.DB == nil {
		return []map[string]any{}
	}
	rows, err := d.DB.Query(ctx, `
		SELECT p.pubkey, p.npub, COALESCE(p.display_name, p.name, ''), p.about, p.picture,
		       p.nip05, p.wot_score, p.wot_rank, p.merchant_shopping_ready, p.service_areas, p.brainstorm_tags
		FROM public.profiles p
		WHERE p.policy_status = 'allowed'
		  AND p.wot_score >= $1
		  AND EXISTS (SELECT 1 FROM public.marketplace_listings ml WHERE ml.pubkey = p.pubkey AND ml.status = 'active')
		  AND ($2 = '' OR cardinality(p.service_areas) = 0 OR $2 = ANY(p.service_areas))
		ORDER BY
		  p.merchant_shopping_ready DESC,
		  (-LN(GREATEST(RANDOM(), 0.000001)) / GREATEST(p.wot_score * 0.65 + p.readiness_score * 0.35, 0.05)) ASC
		LIMIT $3`, minWoT, country, limit)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	return scanMerchantCards(rows)
}

func mergeUniqueStrings(primary, secondary []string) []string {
	if len(primary) == 0 && len(secondary) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(primary)+len(secondary))
	out := make([]string, 0, len(primary)+len(secondary))
	for _, list := range [][]string{primary, secondary} {
		for _, s := range list {
			if s == "" {
				continue
			}
			if _, dup := seen[s]; !dup {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	return out
}

// categorySQLMembershipClause matches category membership strictly via:
//  1. explicit shortlist/Brainstorm candidate coordinates ($2), OR
//  2. whole-token PostgreSQL full-text search on `search_tsv` ($7), OR
//  3. exact/whole-token match against `ml.categories` tags ($7) — never substring ILIKE on listing prose,
//     preventing words like "steak" from matching category keyword "tea".
const categorySQLMembershipClause = `(
		      ml.coordinate = ANY($2::text[])
		      OR EXISTS (
		          SELECT 1 FROM unnest($7::text[]) AS kw
		          WHERE ml.search_tsv @@ plainto_tsquery('english', kw)
		             OR EXISTS (
		                 SELECT 1
		                 FROM unnest(ml.categories) AS cat,
		                      regexp_split_to_table(lower(cat), '[^a-z0-9]+') AS cat_tok
		                 WHERE lower(btrim(cat)) = lower(btrim(kw)) OR cat_tok = lower(btrim(kw))
		             )
		      )
		  )`

// matchesCategoryKeywordsWholeToken mirrors categorySQLMembershipClause in Go for unit testing.
func matchesCategoryKeywordsWholeToken(text string, categories []string, catTerms []string) bool {
	if len(catTerms) == 0 {
		return false
	}
	termSet := make(map[string]struct{}, len(catTerms))
	for _, kw := range catTerms {
		k := strings.ToLower(strings.TrimSpace(kw))
		if k != "" {
			termSet[k] = struct{}{}
		}
	}
	splitTokens := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
			return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
		})
	}
	for _, tok := range splitTokens(text) {
		if _, ok := termSet[tok]; ok {
			return true
		}
	}
	for _, cat := range categories {
		normCat := strings.ToLower(strings.TrimSpace(cat))
		if _, ok := termSet[normCat]; ok {
			return true
		}
		for _, tok := range splitTokens(normCat) {
			if _, ok := termSet[tok]; ok {
				return true
			}
		}
	}
	return false
}

// queryCategoryProductsBySearch evaluates category membership (preloaded/Brainstorm candidate coordinates
// OR any configured category keyword as a whole token) together with the shopper's text query and
// eligibility predicates before applying LIMIT, so matches ranked past the 60-item browse cache are never lost.
func (d *Dependencies) queryCategoryProductsBySearch(
	ctx context.Context,
	seedCoords []string,
	categoryQuery string,
	qFilter string,
	country string,
	minWoT float64,
	limit int,
) []map[string]any {
	if d.DB == nil {
		return []map[string]any{}
	}
	q := security.SanitizeSearchQuery(qFilter, 256)
	if q == "" {
		return d.hydrateCategoryProducts(ctx, seedCoords, "", country, minWoT, limit)
	}
	catTerms := brainstorm.UniqueSearchTerms(security.SanitizeSearchQuery(categoryQuery, 256))
	if len(seedCoords) == 0 && len(catTerms) == 0 {
		return []map[string]any{}
	}

	qLike := "%" + security.EscapeILIKE(q) + "%"

	rows, err := d.DB.Query(ctx, `
		SELECT ml.coordinate, ml.event_id, ml.pubkey, ml.d_tag, ml.title, ml.summary,
		       ml.price_amount, ml.price_currency, ml.image_urls,
		       ml.product_shopping_ready, p.merchant_shopping_ready,
		       COALESCE(p.display_name, p.name, ''), p.wot_score
		FROM public.marketplace_listings ml
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE `+db.EligibleListingWhereSQL("$1", "$3")+`
		  AND `+categorySQLMembershipClause+`
		  AND (
		      ml.search_tsv @@ websearch_to_tsquery('english', $4)
		      OR ml.title ILIKE $5 ESCAPE '\'
		      OR ml.summary ILIKE $5 ESCAPE '\'
		      OR ml.content ILIKE $5 ESCAPE '\'
		      OR EXISTS (SELECT 1 FROM unnest(ml.categories) AS cat WHERE cat ILIKE $5 ESCAPE '\')
		  )
		ORDER BY
		  (p.merchant_shopping_ready AND ml.product_shopping_ready) DESC,
		  COALESCE(array_position($2::text[], ml.coordinate), 999999) ASC,
		  ts_rank(ml.search_tsv, websearch_to_tsquery('english', $4)) DESC,
		  p.wot_score DESC,
		  ml.event_created_at DESC
		LIMIT $6`,
		minWoT, nonNilStrs(seedCoords), country, q, qLike, limit, nonNilStrs(catTerms))
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	return scanProductCards(rows)
}

func (d *Dependencies) hydrateCategoryProducts(
	ctx context.Context,
	candidateCoords []string,
	qFilter string,
	country string,
	minWoT float64,
	limit int,
) []map[string]any {
	if d.DB == nil || len(candidateCoords) == 0 {
		return []map[string]any{}
	}
	q := security.SanitizeSearchQuery(qFilter, 256)
	if q == "" {
		return d.hydrateProductsWithFoundationRules(ctx, candidateCoords, "", "", country, minWoT, limit)
	}
	qLike := "%" + security.EscapeILIKE(q) + "%"
	rows, err := d.DB.Query(ctx, `
		SELECT ml.coordinate, ml.event_id, ml.pubkey, ml.d_tag, ml.title, ml.summary,
		       ml.price_amount, ml.price_currency, ml.image_urls,
		       ml.product_shopping_ready, p.merchant_shopping_ready,
		       COALESCE(p.display_name, p.name, ''), p.wot_score
		FROM public.marketplace_listings ml
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE `+db.EligibleListingWhereSQL("$1", "$3")+`
		  AND ml.coordinate = ANY($2::text[])
		  AND (
		      ml.search_tsv @@ websearch_to_tsquery('english', $4)
		      OR ml.title ILIKE $5 ESCAPE '\'
		      OR ml.summary ILIKE $5 ESCAPE '\'
		      OR ml.content ILIKE $5 ESCAPE '\'
		      OR EXISTS (SELECT 1 FROM unnest(ml.categories) AS cat WHERE cat ILIKE $5 ESCAPE '\')
		  )
		ORDER BY
		  (p.merchant_shopping_ready AND ml.product_shopping_ready) DESC,
		  COALESCE(array_position($2::text[], ml.coordinate), 999999) ASC,
		  p.wot_score DESC,
		  ml.event_created_at DESC
		LIMIT $6`,
		minWoT, nonNilStrs(candidateCoords), country, q, qLike, limit)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	return scanProductCards(rows)
}

func (d *Dependencies) hydrateProductsWithFoundationRules(
	ctx context.Context,
	orderedCoords []string,
	category string,
	merchantPK string,
	country string,
	minWoT float64,
	limit int,
) []map[string]any {
	return d.hydrateProductsWithFormat(ctx, orderedCoords, category, merchantPK, "", country, minWoT, limit)
}

func (d *Dependencies) hydrateProductsWithFormat(
	ctx context.Context,
	orderedCoords []string,
	category string,
	merchantPK string,
	productFormat string,
	country string,
	minWoT float64,
	limit int,
) []map[string]any {
	if d.DB == nil {
		return []map[string]any{}
	}
	rows, err := d.DB.Query(ctx, `
		SELECT ml.coordinate, ml.event_id, ml.pubkey, ml.d_tag, ml.title, ml.summary,
		       ml.price_amount, ml.price_currency, ml.image_urls,
		       ml.product_shopping_ready, p.merchant_shopping_ready,
		       COALESCE(p.display_name, p.name, ''), p.wot_score
		FROM public.marketplace_listings ml
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE `+db.EligibleListingWhereSQL("$1", "$5")+`
		  AND (cardinality($2::text[]) = 0 OR ml.coordinate = ANY($2::text[]))
		  AND ($3 = '' OR $3 = ANY(ml.categories))
		  AND ($4 = '' OR ml.pubkey = $4)
		  AND ($7 = '' OR ml.product_format = $7)
		ORDER BY
		  (p.merchant_shopping_ready AND ml.product_shopping_ready) DESC,
		  CASE WHEN cardinality($2::text[]) > 0 THEN COALESCE(array_position($2::text[], ml.coordinate), 999999) ELSE 999999 END ASC,
		  p.wot_score DESC,
		  ml.event_created_at DESC
		LIMIT $6`,
		minWoT, nonNilStrs(orderedCoords), category, merchantPK, country, limit, productFormat)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	return scanProductCards(rows)
}

func (d *Dependencies) hydrateMerchantsWithFoundationRules(
	ctx context.Context,
	orderedPubkeys []string,
	country string,
	minWoT float64,
	limit int,
) []map[string]any {
	if d.DB == nil {
		return []map[string]any{}
	}
	rows, err := d.DB.Query(ctx, `
		SELECT p.pubkey, p.npub, COALESCE(p.display_name, p.name, ''), p.about, p.picture,
		       p.nip05, p.wot_score, p.wot_rank, p.merchant_shopping_ready, p.service_areas, p.brainstorm_tags
		FROM public.profiles p
		WHERE p.policy_status = 'allowed'
		  AND p.wot_score >= $1
		  AND (cardinality($2::text[]) = 0 OR p.pubkey = ANY($2::text[]))
		  AND ($3 = '' OR cardinality(p.service_areas) = 0 OR $3 = ANY(p.service_areas))
		ORDER BY
		  p.merchant_shopping_ready DESC,
		  CASE WHEN cardinality($2::text[]) > 0 THEN COALESCE(array_position($2::text[], p.pubkey), 999999) ELSE 999999 END ASC,
		  p.wot_score DESC
		LIMIT $4`, minWoT, nonNilStrs(orderedPubkeys), country, limit)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	return scanMerchantCards(rows)
}

func (d *Dependencies) queryDiscoveryEvents(ctx context.Context, includeEnded bool, q string, limit int) []map[string]any {
	if d.DB == nil {
		return []map[string]any{}
	}
	q = security.SanitizeSearchQuery(q, 256)
	qLike := security.EscapeILIKE(q)
	nowUnix := time.Now().Unix()
	rows, err := d.DB.Query(ctx, `
		SELECT em.coordinate, em.d_tag, em.title, em.description, em.organizer_pubkey,
		       em.collection_mode, em.collection_rate_bps, cardinality(em.admitted_pubkeys),
		       occ.coordinate, occ.start_ts, occ.end_ts, occ.location,
		       CASE
		         WHEN occ.start_ts <= $1 AND (occ.end_ts IS NULL OR occ.end_ts > $1) THEN 'active'
		         WHEN occ.start_ts > $1 THEN 'upcoming'
		         ELSE 'ended'
		       END AS lifecycle_state
		FROM public.event_markets em
		LEFT JOIN public.calendar_occurrences occ
		  ON (occ.coordinate = em.schedule_coordinate OR occ.coordinate = ANY(
		      SELECT unnest(s.member_coordinates) FROM public.calendar_occurrences s WHERE s.coordinate = em.schedule_coordinate
		  ))
		WHERE em.status = 'open'
		  AND em.policy_status = 'allowed'
		  AND (occ.status IS NULL OR occ.status = 'active')
		  AND ($2 = TRUE OR occ.end_ts IS NULL OR occ.end_ts > $1)
		  AND ($3 = '' OR em.search_tsv @@ websearch_to_tsquery('english', $3) OR em.title ILIKE '%' || $5 || '%' ESCAPE '\')
		ORDER BY
		  CASE
		    WHEN occ.start_ts <= $1 AND (occ.end_ts IS NULL OR occ.end_ts > $1) THEN 0
		    WHEN occ.start_ts > $1 THEN 1
		    ELSE 2
		  END ASC,
		  COALESCE(occ.start_ts, 9999999999) ASC
		LIMIT $4`, nowUnix, includeEnded, q, limit, qLike)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()

	var events []map[string]any
	for rows.Next() {
		var mCoord, mD, mTitle, mDesc, orgPK, colMode, state string
		var rateBPS, rosterCount int
		var occCoord, locStr *string
		var sTS, eTS *int64
		if rows.Scan(&mCoord, &mD, &mTitle, &mDesc, &orgPK, &colMode, &rateBPS, &rosterCount, &occCoord, &sTS, &eTS, &locStr, &state) == nil {
			events = append(events, map[string]any{
				"market_coordinate":     mCoord,
				"market_d":              mD,
				"title":                 mTitle,
				"description":           mDesc,
				"organizer_pubkey":      orgPK,
				"collection_mode":       colMode,
				"collection_rate_bps":   rateBPS,
				"admitted_merchants":    rosterCount,
				"occurrence_coordinate": occCoord,
				"start_ts":              sTS,
				"end_ts":                eTS,
				"location":              locStr,
				"lifecycle_state":       state,
			})
		}
	}
	return events
}

func (d *Dependencies) queryVerifiedEventCatalog(
	ctx context.Context,
	marketRef string,
	occRef string,
	merchantPK string,
	q string,
	limit int,
	offset int,
) []map[string]any {
	if d.DB == nil {
		return []map[string]any{}
	}
	qLike := security.EscapeILIKE(security.SanitizeSearchQuery(q, 256))
	rows, err := d.DB.Query(ctx, `
		SELECT market_coordinate, market_title, occurrence_coordinate, occurrence_title,
		       start_ts, end_ts, occurrence_location,
		       booth_coordinate, booth_event_id, merchant_pubkey, handoff_mode, pickup_label, terms_hash,
		       product_coordinate, product_title, product_summary, product_type, product_format,
		       image_urls, event_quantity, effective_price_amount, effective_price_currency,
		       effective_price_frequency, is_event_price_override,
		       COALESCE(merchant_display_name, merchant_name, ''), merchant_wot_score,
		       (merchant_shopping_ready AND product_shopping_ready) AS checkout_ready
		FROM public.v_verified_event_catalog
		WHERE (market_coordinate = $1 OR market_d = $1)
		  AND ($2 = '' OR occurrence_coordinate = $2 OR occurrence_d = $2)
		  AND ($3 = '' OR merchant_pubkey = $3)
		  AND ($4 = '' OR product_title ILIKE '%' || $4 || '%' ESCAPE '\' OR COALESCE(product_summary, '') ILIKE '%' || $4 || '%' ESCAPE '\')
		ORDER BY (merchant_shopping_ready AND product_shopping_ready) DESC, merchant_wot_score DESC, product_title ASC
		LIMIT $5 OFFSET $6`, marketRef, occRef, merchantPK, qLike, limit, offset)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()

	var items []map[string]any
	for rows.Next() {
		var mCoord, mTitle, oCoord, oTitle, oLoc, bCoord, bEvID, mPK, tHash string
		var pCoord, pTitle, pType, pFormat, effCurr, mName string
		var pSummary, handoff, pickupLabel, effFreq *string
		var sTS, eTS *int64
		var imgs []string
		var qty *int
		var effPrice, wot float64
		var isOverride, ready bool

		if rows.Scan(
			&mCoord, &mTitle, &oCoord, &oTitle, &sTS, &eTS, &oLoc,
			&bCoord, &bEvID, &mPK, &handoff, &pickupLabel, &tHash,
			&pCoord, &pTitle, &pSummary, &pType, &pFormat,
			&imgs, &qty, &effPrice, &effCurr, &effFreq, &isOverride,
			&mName, &wot, &ready,
		) == nil {
			items = append(items, map[string]any{
				"market_coordinate":        mCoord,
				"market_title":             mTitle,
				"occurrence_coordinate":    oCoord,
				"occurrence_title":         oTitle,
				"start_ts":                 sTS,
				"end_ts":                   eTS,
				"occurrence_location":      oLoc,
				"booth_coordinate":         bCoord,
				"booth_30410_event_id":     bEvID,
				"merchant_pubkey":          mPK,
				"merchant_name":            mName,
				"merchant_wot_score":       wot,
				"handoff_mode":             handoff,
				"pickup_label":             pickupLabel,
				"terms_hash":               tHash,
				"product_coordinate":       pCoord,
				"product_title":            pTitle,
				"product_summary":          pSummary,
				"product_type":             pType,
				"product_format":           pFormat,
				"image_urls":               imgs,
				"event_quantity":           qty,
				"effective_price_amount":   effPrice,
				"effective_price_currency": effCurr,
				"effective_price_freq":     effFreq,
				"is_event_price_override":  isOverride,
				"checkout_ready":           ready,
			})
		}
	}
	return items
}

type pgRows interface {
	Next() bool
	Scan(dest ...any) error
}

func scanProductCards(rows pgRows) []map[string]any {
	out := []map[string]any{}
	for rows.Next() {
		var coord, evID, pk, dTag, title, curr, mName string
		var summary *string
		var price, wot float64
		var imgs []string
		var prodReady, merchReady bool
		if rows.Scan(&coord, &evID, &pk, &dTag, &title, &summary, &price, &curr, &imgs, &prodReady, &merchReady, &mName, &wot) == nil {
			out = append(out, map[string]any{
				"coordinate":              coord,
				"event_id":                evID,
				"pubkey":                  pk,
				"d_tag":                   dTag,
				"title":                   title,
				"summary":                 summary,
				"price_amount":            price,
				"price_currency":          curr,
				"image_urls":              imgs,
				"product_shopping_ready":  prodReady,
				"merchant_shopping_ready": merchReady,
				"unilateral_checkout":     prodReady && merchReady,
				"merchant_name":           mName,
				"merchant_wot_score":      wot,
			})
		}
	}
	return out
}

func scanMerchantCards(rows pgRows) []map[string]any {
	out := []map[string]any{}
	for rows.Next() {
		var pk, name string
		var npub, about, pic, nip05 *string
		var wot float64
		var rank int
		var ready bool
		var areas, tags []string
		if rows.Scan(&pk, &npub, &name, &about, &pic, &nip05, &wot, &rank, &ready, &areas, &tags) == nil {
			out = append(out, map[string]any{
				"pubkey":                  pk,
				"npub":                    npub,
				"name":                    name,
				"about":                   about,
				"picture":                 pic,
				"nip05":                   nip05,
				"wot_score":               wot,
				"wot_rank":                rank,
				"merchant_shopping_ready": ready,
				"service_areas":           areas,
				"brainstorm_tags":         tags,
			})
		}
	}
	return out
}
