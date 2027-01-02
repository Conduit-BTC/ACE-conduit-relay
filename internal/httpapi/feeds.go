package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/auth"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
	"github.com/go-chi/chi/v5"
)

type cachedSampleEntry struct {
	products  []map[string]any
	expiresAt time.Time
}

var (
	sampleCacheMu sync.RWMutex
	sampleCache   = map[string]cachedSampleEntry{}
)

const (
	freeSampleCacheTTL        = 5 * time.Minute
	maxFreeSampleCacheEntries = 256
)

func normalizeSampleCountry(raw string) string {
	c := strings.ToUpper(strings.TrimSpace(raw))
	if len(c) != 2 || c[0] < 'A' || c[0] > 'Z' || c[1] < 'A' || c[1] > 'Z' {
		return ""
	}
	return c
}

// capCombined trims products and merchants so len(prods)+len(merch) <= maxCombined
// while preserving both groups when both have results (§4.1 combined page caps).
func capCombined(prods, merch []map[string]any, maxCombined int) ([]map[string]any, []map[string]any) {
	if maxCombined <= 0 || len(prods)+len(merch) <= maxCombined {
		return prods, merch
	}
	prodTarget := (maxCombined * 3) / 4
	if prodTarget == 0 {
		prodTarget = 1
	}
	if len(prods) > prodTarget {
		merchKeep := min(len(merch), maxCombined-prodTarget)
		prodKeep := min(len(prods), maxCombined-merchKeep)
		return prods[:prodKeep], merch[:merchKeep]
	}
	merchKeep := max(0, maxCombined-len(prods))
	return prods, merch[:min(len(merch), merchKeep)]
}

// handleFavoritesFeed implements Conduit Favorites / Featured using Efraimidis-Spirakis
// weighted random sampling (-LN(RANDOM()) / weight) over WoT + Shopping Readiness weights.
func (d *Dependencies) handleFavoritesFeed(w http.ResponseWriter, r *http.Request) {
	loc := ResolveShopperLocation(r)
	limit := clampLimit(r.URL.Query().Get("limit"), 24, 48)
	minWoT := parseFloatOr(r.URL.Query().Get("min_wot"), d.Cfg.MinDiscoverWoT)
	isPaid, _ := r.Context().Value(paidOrEntitledCtxKey).(bool)
	grant, _ := r.Context().Value(accessGrantCtxKey).(string)

	products := d.queryWeightedProducts(r.Context(), loc.Country, minWoT, limit)
	products = d.Rules.ApplyProductPlacement(r.Context(), d.DB, "favorites", products, loc.Country)
	if pol, ok := d.Rules.Capability("feed:favorites"); ok {
		pol.Delivery.MinWoTScore = minWoT
		products = d.Rules.ApplyDeliveryRules(products, isPaid, pol)
	}
	merchants := d.queryWeightedMerchants(r.Context(), loc.Country, minWoT, limit)
	products, merchants = capCombined(products, merchants, limit)

	writeJSON(w, http.StatusOK, map[string]any{
		"access_grant":                grant,
		"shopper_location":            loc,
		"observer_pubkey":             d.Cfg.ConduitRootObserverPubkey,
		"non_reservable_display_only": true,
		"products":                    products,
		"merchants":                   merchants,
	})
}

// handleSearchFeed implements Unified & Scoped Search across all 5 surfaces in Conduit Feeds V1 Scope:
// `all` (products + merchants groups), `products`, `merchants`, `events`, and `event_catalog`.
func (d *Dependencies) handleSearchFeed(w http.ResponseWriter, r *http.Request) {
	// External caches cannot recheck grants or follow changes. ACE caches by observer internally.
	w.Header().Set("Cache-Control", "private, no-store")
	loc := ResolveShopperLocation(r)
	q := security.SanitizeSearchQuery(r.URL.Query().Get("q"), 256)
	scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	if scope == "" {
		scope = "all"
	}
	category := security.SanitizeSearchQuery(strings.ToLower(r.URL.Query().Get("category")), 64)
	merchantPK := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("merchant_pubkey")))
	if merchantPK != "" && !nostr.IsValid32ByteHex(merchantPK) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-hex merchant_pubkey"})
		return
	}
	marketRef := security.SanitizeSearchQuery(r.URL.Query().Get("market"), 160)
	occRef := security.SanitizeSearchQuery(r.URL.Query().Get("occurrence"), 160)
	observer := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("observer")))
	var caller string
	if d.Cfg.NIP98AuthEnabled {
		caller, _ = auth.GetNIP98Pubkey(r.Context())
	}
	if observer == "me" {
		if caller != "" {
			observer = caller
		} else {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "observer=me requires NIP-98 authentication"})
			return
		}
	} else if observer != "" && !nostr.IsValid32ByteHex(observer) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-hex observer pubkey"})
		return
	}
	minWoT := parseFloatOr(r.URL.Query().Get("min_wot"), d.Cfg.MinDiscoverWoT)
	maxLimit := 24
	if scope == "event_catalog" && marketRef != "" {
		maxLimit = 48
	}
	limit := clampLimit(r.URL.Query().Get("limit"), 24, maxLimit)
	offset := clampOffset(r.URL.Query().Get("offset"))

	if scope == "event_catalog" && marketRef != "" {
		items := d.queryVerifiedEventCatalog(r.Context(), marketRef, occRef, merchantPK, q, limit, offset)
		writeJSON(w, http.StatusOK, map[string]any{
			"scope":                       "event_catalog",
			"source":                      "supabase_verified_catalog",
			"shopper_location":            loc,
			"non_reservable_display_only": true,
			"items":                       items,
		})
		return
	}

	if scope == "events" {
		events := d.queryDiscoveryEvents(r.Context(), r.URL.Query().Get("include_ended") == "true", q, limit)
		writeJSON(w, http.StatusOK, map[string]any{
			"scope":            "events",
			"shopper_location": loc,
			"events":           events,
		})
		return
	}

	if d.BS == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "search service unavailable"})
		return
	}
	res, err := d.BS.SearchAs(r.Context(), caller, brainstorm.SearchRequest{
		Scope:          scope,
		Query:          q,
		Category:       category,
		MerchantPubkey: merchantPK,
		ObserverPubkey: observer,
		Country:        loc.Country,
		Region:         loc.Region,
		MinWoT:         minWoT,
		Limit:          limit,
	})
	if err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, brainstorm.ErrInvalidObserver):
			code = http.StatusBadRequest
		case errors.Is(err, brainstorm.ErrObserverAuth):
			code = http.StatusUnauthorized
		case errors.Is(err, brainstorm.ErrObserverDenied):
			code = http.StatusForbidden
		case errors.Is(err, brainstorm.ErrObserverUnavailable):
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}

	resp := map[string]any{
		"scope":                       scope,
		"source":                      res.Source,
		"observer_pubkey":             res.ObserverPubkey,
		"observer_fallback":           res.ObserverFallback,
		"shopper_location":            loc,
		"non_reservable_display_only": true,
	}

	if res.ObserverFallback {
		resp["requested_observer_pubkey"] = res.RequestedObserverPubkey
	}
	if scope == "all" || scope == "products" {
		prods := []map[string]any{}
		if len(res.Coordinates) > 0 {
			prods = d.hydrateProductsWithFoundationRules(r.Context(), res.Coordinates, category, merchantPK, loc.Country, minWoT, limit)
		}
		prods = d.Rules.ApplyProductPlacementWithFilters(r.Context(), d.DB, "search", prods, loc.Country, category, "")
		if pol, ok := d.Rules.Capability("feed:search"); ok {
			pol.Delivery.MinWoTScore = minWoT
			isPaid, _ := r.Context().Value(paidOrEntitledCtxKey).(bool)
			prods = d.Rules.ApplyDeliveryRules(prods, isPaid, pol)
		}
		if limit > 0 && len(prods) > limit {
			prods = prods[:limit]
		}
		resp["products"] = prods
	}
	if scope == "all" || scope == "merchants" {
		merch := []map[string]any{}
		if len(res.MatchedPubkeys) > 0 {
			merch = d.hydrateMerchantsWithFoundationRules(r.Context(), res.MatchedPubkeys, loc.Country, minWoT, limit)
		}
		if pol, ok := d.Rules.Capability("feed:search"); ok {
			pol.Delivery.MinWoTScore = minWoT
			isPaid, _ := r.Context().Value(paidOrEntitledCtxKey).(bool)
			merch = d.Rules.ApplyDeliveryRules(merch, isPaid, pol)
		}
		resp["merchants"] = merch
	}

	if scope == "all" {
		prods, _ := resp["products"].([]map[string]any)
		merch, _ := resp["merchants"].([]map[string]any)
		prods, merch = capCombined(prods, merch, limit)
		resp["products"] = prods
		resp["merchants"] = merch
	}

	writeJSON(w, http.StatusOK, resp)
}

func (d *Dependencies) handleListCategories(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	rows, err := d.DB.Query(r.Context(), `
		SELECT slug, display_name, description, brainstorm_query, sort_order, last_preloaded_at, cardinality(cached_listing_coordinates)
		FROM public.category_feeds
		WHERE is_active = TRUE
		ORDER BY sort_order ASC`)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	var categories []map[string]any
	for rows.Next() {
		var slug, name, bsQuery string
		var desc *string
		var order, cachedCnt int
		var preloadedAt *time.Time
		if rows.Scan(&slug, &name, &desc, &bsQuery, &order, &preloadedAt, &cachedCnt) == nil {
			categories = append(categories, map[string]any{
				"slug":              slug,
				"display_name":      name,
				"description":       desc,
				"brainstorm_query":  bsQuery,
				"sort_order":        order,
				"cached_item_count": cachedCnt,
				"last_preloaded_at": preloadedAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"categories": categories})
}

func (d *Dependencies) handleCategoryFeed(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	slug := chi.URLParam(r, "slug")
	loc := ResolveShopperLocation(r)
	qFilter := security.SanitizeSearchQuery(r.URL.Query().Get("q"), 256)
	limit := clampLimit(r.URL.Query().Get("limit"), 24, 24)
	minWoT := parseFloatOr(r.URL.Query().Get("min_wot"), d.Cfg.MinDiscoverWoT)

	var displayName, bsQuery string
	var cachedCoords []string
	err := d.DB.QueryRow(r.Context(), `
		SELECT display_name, brainstorm_query, cached_listing_coordinates
		FROM public.category_feeds
		WHERE slug = $1 AND is_active = TRUE`, slug).Scan(&displayName, &bsQuery, &cachedCoords)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "category not found"})
		return
	}

	source := "category_preloaded_cache"
	var products []map[string]any
	if qFilter != "" {
		var queryCoords []string
		if d.BS != nil {
			bsCtx, bsCancel := context.WithTimeout(r.Context(), 5*time.Second)
			qCoords, qSource := d.BS.SearchCategoryWithQuery(bsCtx, bsQuery, qFilter, loc.Country, minWoT, max(60, limit))
			bsCancel()
			queryCoords = qCoords
			if qSource != "" {
				source = qSource
			}
		}
		seedCoords := mergeUniqueStrings(queryCoords, cachedCoords)
		products = d.queryCategoryProductsBySearch(r.Context(), seedCoords, bsQuery, qFilter, loc.Country, minWoT, limit)
	} else {
		if len(cachedCoords) == 0 && d.BS != nil {
			bsCtx, bsCancel := context.WithTimeout(r.Context(), 5*time.Second)
			coords, resolvedSource := d.BS.ResolveCategoryCoordinatesForRequest(bsCtx, bsQuery, loc.Country, minWoT, max(60, limit))
			bsCancel()
			cachedCoords = coords
			if resolvedSource != "" {
				source = resolvedSource
			}
		}
		products = d.hydrateCategoryProducts(r.Context(), cachedCoords, "", loc.Country, minWoT, limit)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"slug":                        slug,
		"display_name":                displayName,
		"source":                      source,
		"shopper_location":            loc,
		"non_reservable_display_only": true,
		"products":                    products,
	})
}

// handleEventsDiscoveryFeed orders Active Event Markets first, then Upcoming by start_ts ASC,
// and optionally Historical/Ended events last.
func (d *Dependencies) handleEventsDiscoveryFeed(w http.ResponseWriter, r *http.Request) {
	includeEnded := r.URL.Query().Get("include_ended") == "true"
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := clampLimit(r.URL.Query().Get("limit"), 24, 24)

	events := d.queryDiscoveryEvents(r.Context(), includeEnded, q, limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"include_ended": includeEnded,
		"events":        events,
	})
}

// handleEventCatalogFeed serves the Individual Event Catalog using the PR #15 Redesign 3-layer join.
func (d *Dependencies) handleEventCatalogFeed(w http.ResponseWriter, r *http.Request) {
	marketRef := chi.URLParam(r, "marketRef")
	occRef := strings.TrimSpace(r.URL.Query().Get("occurrence"))
	merchantPK := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("merchant_pubkey")))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := clampLimit(r.URL.Query().Get("limit"), 24, 48)
	offset := clampOffset(r.URL.Query().Get("offset"))

	items := d.queryVerifiedEventCatalog(r.Context(), marketRef, occRef, merchantPK, q, limit, offset)
	writeJSON(w, http.StatusOK, map[string]any{
		"market_ref":                  marketRef,
		"occurrence_filter":           occRef,
		"merchant_filter":             merchantPK,
		"non_reservable_display_only": true,
		"count":                       len(items),
		"items":                       items,
	})
}

func (d *Dependencies) handleFollowingFeed(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	shopperPK := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("pubkey")))
	if shopperPK == "" || shopperPK == "me" {
		if authedPK, ok := auth.GetNIP98Pubkey(r.Context()); ok {
			shopperPK = authedPK
		}
	}
	if !nostr.IsValid32ByteHex(shopperPK) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid 64-char hex ?pubkey= (or NIP-98 auth) required"})
		return
	}
	limit := clampLimit(r.URL.Query().Get("limit"), 24, 24)

	rows, err := d.DB.Query(r.Context(), `
		SELECT ml.coordinate, ml.event_id, ml.pubkey, ml.d_tag, ml.title, ml.summary,
		       ml.price_amount, ml.price_currency, ml.image_urls, ml.product_shopping_ready,
		       COALESCE(p.display_name, p.name, ''), p.wot_score, ml.event_created_at
		FROM public.user_follows uf
		JOIN public.marketplace_listings ml ON ml.pubkey = uf.followed_pubkey
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE uf.follower_pubkey = $1
		  AND ml.status = 'active'
		  AND ml.visibility <> 'hidden'
		  AND ml.policy_status = 'allowed'
		  AND p.policy_status = 'allowed'
		ORDER BY ml.event_created_at DESC
		LIMIT $2`, shopperPK, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	var items []map[string]any
	for rows.Next() {
		var coord, evID, pk, dTag, title, curr, mName string
		var summary *string
		var price, wot float64
		var imgs []string
		var ready bool
		var createdAt int64
		if rows.Scan(&coord, &evID, &pk, &dTag, &title, &summary, &price, &curr, &imgs, &ready, &mName, &wot, &createdAt) == nil {
			items = append(items, map[string]any{
				"coordinate":             coord,
				"event_id":               evID,
				"pubkey":                 pk,
				"d_tag":                  dTag,
				"title":                  title,
				"summary":                summary,
				"price_amount":           price,
				"price_currency":         curr,
				"image_urls":             imgs,
				"product_shopping_ready": ready,
				"merchant_name":          mName,
				"merchant_wot_score":     wot,
				"created_at":             createdAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleCustomRulesetFeed dynamically serves any feed configured under `"feed:custom:<feedKey>"`
// in `config/monetization_rules.json` or Supabase `public.monetization_rulesets`.
func (d *Dependencies) handleCustomRulesetFeed(w http.ResponseWriter, r *http.Request) {
	feedKey := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "feedKey")))
	capKey := "feed:custom:" + feedKey
	pol, exists := d.Rules.Capability(capKey)
	if !exists || !pol.Enabled {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "custom feed '" + feedKey + "' not found or disabled in ruleset"})
		return
	}
	const maxCustomFeedOffset = 400
	if clampOffset(r.URL.Query().Get("offset")) > maxCustomFeedOffset {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "offset exceeds maximum supported window of 400"})
		return
	}

	d.gateCapability(capKey, "feed_custom_"+feedKey, pol.PriceSats)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
		loc := ResolveShopperLocation(r2)
		isPaid, _ := r2.Context().Value(paidOrEntitledCtxKey).(bool)
		grant, _ := r2.Context().Value(accessGrantCtxKey).(string)

		q := security.SanitizeSearchQuery(r2.URL.Query().Get("q"), 256)
		cat := security.SanitizeSearchQuery(strings.ToLower(r2.URL.Query().Get("category")), 64)
		prodFormat := strings.ToLower(strings.TrimSpace(r2.URL.Query().Get("format")))
		offset := clampOffset(r2.URL.Query().Get("offset"))

		// §4.5: Free sample supports country filter only, no pagination, and serves
		// from a periodically refreshed cached snapshot of up to 5 products.
		if !isPaid {
			if q != "" || cat != "" || prodFormat != "" || offset > 0 {
				writeJSON(w2, http.StatusBadRequest, map[string]string{
					"error": "free sample supports country filter only without pagination; use ?full=true with L402 payment for filtered or paginated access",
				})
				return
			}
			sampleLimit := pol.Delivery.FreeMaxLimit
			if sampleLimit <= 0 {
				sampleLimit = 5
			}
			limit := clampLimit(r2.URL.Query().Get("limit"), sampleLimit, sampleLimit)
			normCountry := normalizeSampleCountry(loc.Country)
			cacheKey := feedKey + ":" + normCountry
			var sample []map[string]any
			now := time.Now()
			sampleCacheMu.RLock()
			entry, hit := sampleCache[cacheKey]
			sampleCacheMu.RUnlock()
			if hit && now.Before(entry.expiresAt) {
				sample = entry.products
			} else {
				minWoT := pol.Delivery.MinWoTScore
				if minWoT <= 0 {
					minWoT = d.Cfg.MinDiscoverWoT
				}
				sample = d.hydrateProductsWithFormat(r2.Context(), nil, "", "", "", normCountry, minWoT, sampleLimit*2)
				sample = d.Rules.ApplyProductPlacementWithFilters(r2.Context(), d.DB, capKey, sample, normCountry, "", "")
				sample = d.Rules.ApplyDeliveryRules(sample, false, pol)
				if len(sample) > sampleLimit {
					sample = sample[:sampleLimit]
				}
				sampleCacheMu.Lock()
				for k, v := range sampleCache {
					if !now.Before(v.expiresAt) {
						delete(sampleCache, k)
					}
				}
				if len(sampleCache) >= maxFreeSampleCacheEntries {
					clear(sampleCache)
				}
				sampleCache[cacheKey] = cachedSampleEntry{products: sample, expiresAt: now.Add(freeSampleCacheTTL)}
				sampleCacheMu.Unlock()
			}
			out := sample
			if len(out) > limit {
				out = out[:limit]
			}
			writeJSON(w2, http.StatusOK, map[string]any{
				"feed_key":                    feedKey,
				"capability":                  capKey,
				"access_grant":                grant,
				"paid_or_subscriber_entitled": false,
				"source":                      "cached_free_sample",
				"shopper_location":            loc,
				"non_reservable_display_only": true,
				"count":                       len(out),
				"products":                    out,
			})
			return
		}

		if pol.QueryFilter != nil {
			if q == "" {
				q = pol.QueryFilter.Query
			}
			if cat == "" {
				cat = strings.ToLower(pol.QueryFilter.Category)
			}
			if prodFormat == "" && pol.QueryFilter.ProductFormat != "" {
				prodFormat = strings.ToLower(strings.TrimSpace(pol.QueryFilter.ProductFormat))
			}
		}
		if prodFormat != "" && prodFormat != "digital" && prodFormat != "physical" {
			prodFormat = ""
		}

		maxLim := pol.Delivery.PaidMaxLimit
		if !isPaid && pol.Delivery.FreeMaxLimit > 0 {
			maxLim = pol.Delivery.FreeMaxLimit
		}
		if maxLim <= 0 {
			maxLim = 50
		}
		limit := clampLimit(r2.URL.Query().Get("limit"), maxLim, maxLim)
		minWoT := pol.Delivery.MinWoTScore
		if minWoT <= 0 {
			minWoT = d.Cfg.MinDiscoverWoT
		}

		fetchWindow := min(limit+offset, maxCustomFeedOffset+maxLim)
		var products []map[string]any
		source := "supabase_ruleset_feed"
		if q != "" {
			var coords []string
			if d.BS != nil {
				searchLimit := min(limit, 100)
				if prodFormat != "" || cat != "" {
					searchLimit = min(max(limit*4, 40), 100)
				}
				if sr, err := d.BS.Search(r2.Context(), brainstorm.SearchRequest{
					Scope:         "products",
					Query:         q,
					Category:      cat,
					ProductFormat: prodFormat,
					Country:       loc.Country,
					MinWoT:        minWoT,
					Limit:         searchLimit,
				}); err == nil {
					coords = sr.Coordinates
					source = sr.Source
				}
			}
			if len(coords) > 0 {
				products = d.hydrateProductsWithFormat(r2.Context(), coords, cat, "", prodFormat, loc.Country, minWoT, min(limit*2, 200))
			}
			// When upstream NIP-50 search lacks format filtering and cuts off matching items, supplement from local format-filtered FTS
			if len(products) < limit {
				localMatches := d.queryLocalFormatMatchedProducts(r2.Context(), q, cat, prodFormat, loc.Country, minWoT, min(limit*2, 200))
				seen := make(map[string]bool, len(products))
				for _, p := range products {
					if c, ok := p["coordinate"].(string); ok {
						seen[c] = true
					}
				}
				for _, lp := range localMatches {
					c, _ := lp["coordinate"].(string)
					if !seen[c] {
						seen[c] = true
						products = append(products, lp)
					}
				}
			}
		} else {
			products = d.hydrateProductsWithFormat(r2.Context(), nil, cat, "", prodFormat, loc.Country, minWoT, min(fetchWindow*2, 500))
		}
		products = d.Rules.ApplyProductPlacementWithFilters(r2.Context(), d.DB, capKey, products, loc.Country, cat, prodFormat)
		deliveryPol := pol
		deliveryPol.Delivery.PaidMaxLimit = fetchWindow
		products = d.Rules.ApplyDeliveryRules(products, isPaid, deliveryPol)
		if offset > 0 {
			if offset >= len(products) {
				products = []map[string]any{}
			} else {
				products = products[offset:]
			}
		}
		if limit > 0 && len(products) > limit {
			products = products[:limit]
		}

		writeJSON(w2, http.StatusOK, map[string]any{
			"feed_key":                    feedKey,
			"capability":                  capKey,
			"access_grant":                grant,
			"paid_or_subscriber_entitled": isPaid,
			"source":                      source,
			"shopper_location":            loc,
			"non_reservable_display_only": true,
			"count":                       len(products),
			"products":                    products,
		})
	})).ServeHTTP(w, r)
}

// handleProductLookup serves a single public kind:30402 product listing by coordinate (§4.1–4.2, free).
func (d *Dependencies) handleProductLookup(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	coord := strings.TrimSpace(chi.URLParam(r, "coordinate"))
	if coord == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "product coordinate required"})
		return
	}
	var eventID, pubkey, dTag, title, currency, status, visibility string
	var summary *string
	var price float64
	var images []string
	var merchantName string
	var createdAt int64
	err := d.DB.QueryRow(r.Context(), `
		SELECT ml.event_id, ml.pubkey, ml.d_tag, ml.title, ml.summary,
		       ml.price_amount, ml.price_currency, ml.image_urls,
		       ml.status, ml.visibility, COALESCE(p.display_name, p.name, ''), ml.event_created_at
		FROM public.marketplace_listings ml
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE ml.coordinate = $1
		  AND ml.status = 'active'
		  AND ml.visibility <> 'hidden'
		  AND ml.policy_status = 'allowed'
		  AND p.policy_status = 'allowed'`, coord).
		Scan(&eventID, &pubkey, &dTag, &title, &summary, &price, &currency, &images, &status, &visibility, &merchantName, &createdAt)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "product not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"non_reservable_display_only": true,
		"product": map[string]any{
			"coordinate":     coord,
			"event_id":       eventID,
			"pubkey":         pubkey,
			"d_tag":          dTag,
			"title":          title,
			"summary":        summary,
			"price_amount":   price,
			"price_currency": currency,
			"image_urls":     images,
			"status":         status,
			"visibility":     visibility,
			"merchant_name":  merchantName,
			"created_at":     createdAt,
		},
	})
}

// handleEventLookup serves a single public kind:30409 event market by coordinate or d_tag (§4.1–4.2, free).
func (d *Dependencies) handleEventLookup(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	ref := strings.TrimSpace(chi.URLParam(r, "marketRef"))
	if ref == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "event market identifier required"})
		return
	}
	var coord, dTag, title, desc, orgPK, status, colMode string
	var rateBPS, rosterCount int
	var schedCoord *string
	err := d.DB.QueryRow(r.Context(), `
		SELECT em.coordinate, em.d_tag, em.title, em.description, em.organizer_pubkey,
		       em.status, em.collection_mode, em.collection_rate_bps,
		       cardinality(em.admitted_pubkeys), em.schedule_coordinate
		FROM public.event_markets em
		JOIN public.profiles p ON p.pubkey = em.organizer_pubkey
		WHERE (em.coordinate = $1 OR em.d_tag = $1)
		  AND em.policy_status = 'allowed'
		  AND p.policy_status = 'allowed'
		LIMIT 1`, ref).
		Scan(&coord, &dTag, &title, &desc, &orgPK, &status, &colMode, &rateBPS, &rosterCount, &schedCoord)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event market not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"non_reservable_display_only": true,
		"event": map[string]any{
			"coordinate":          coord,
			"d_tag":               dTag,
			"title":               title,
			"description":         desc,
			"organizer_pubkey":    orgPK,
			"status":              status,
			"collection_mode":     colMode,
			"collection_rate_bps": rateBPS,
			"admitted_merchants":  rosterCount,
			"schedule_coordinate": schedCoord,
		},
	})
}
