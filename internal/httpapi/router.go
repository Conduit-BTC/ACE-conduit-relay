package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"github.com/conduit-market/newrelay/internal/auth"
	"github.com/conduit-market/newrelay/internal/brainstorm"
	"github.com/conduit-market/newrelay/internal/config"
	"github.com/conduit-market/newrelay/internal/contextvm"
	"github.com/conduit-market/newrelay/internal/domain"
	"github.com/conduit-market/newrelay/internal/payments"
	"github.com/conduit-market/newrelay/internal/relay"
	"github.com/conduit-market/newrelay/internal/rules"
	"github.com/conduit-market/newrelay/internal/security"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
)

type accessCtxKey string

const (
	paidOrEntitledCtxKey accessCtxKey = "ace_paid_or_entitled"
	accessGrantCtxKey    accessCtxKey = "ace_access_grant"
)

type Dependencies struct {
	Cfg   *config.Config
	DB    *pgxpool.Pool
	Store *relay.PostgresStore
	BS    *brainstorm.Service
	L402  *payments.L402Service
	CtxVM *contextvm.Server
	Rules *rules.Engine
}

// NewRouter constructs the hardened ACE Relay REST API (`/api/v1/*`).
// Custom Domain & Subdomain Resolution Middleware is intentionally excluded per specification.
func NewRouter(d Dependencies) http.Handler {
	if d.Rules == nil {
		d.Rules = rules.NewEngine(d.Cfg)
	}
	ipExt := security.NewIPExtractor(d.Cfg.TrustedProxyCIDRs)
	httpLimiter := security.NewRateLimiter(d.Cfg.HTTPRateLimitPerMin, max(20, d.Cfg.HTTPRateLimitPerMin/3))
	searchLimiter := security.NewRateLimiter(d.Cfg.SearchRateLimitPerMin, max(8, d.Cfg.SearchRateLimitPerMin/3))
	payLimiter := security.NewRateLimiter(d.Cfg.PaymentRateLimitPerMin, max(4, d.Cfg.PaymentRateLimitPerMin/3))
	nip98 := auth.NewNIP98Verifier(d.Cfg)

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(15 * time.Second))
	r.Use(security.SecurityHeadersMiddleware)
	r.Use(httpLimiter.Middleware(ipExt))
	r.Use(auth.AppGateMiddleware(d.Cfg))
	r.Use(nip98.OptionalMiddleware)

	r.Route("/api/v1", func(v1 chi.Router) {
		v1.Get("/health", d.handleHealth)

		// 1. Marketplace Feeds (governed dynamically by JSON Monetization & Placement Ruleset)
		v1.With(d.gateCapability("feed:favorites", "feed_favorites", 0)).Get("/feeds/favorites", d.handleFavoritesFeed)
		v1.With(d.gateCapability("feed:favorites", "feed_favorites", 0)).Get("/feeds/featured", d.handleFavoritesFeed)
		v1.With(searchLimiter.Middleware(ipExt), d.gateCapability("feed:search", "feed_search", 0)).Get("/feeds/search", d.handleSearchFeed)
		v1.Get("/feeds/categories", d.handleListCategories)
		v1.With(searchLimiter.Middleware(ipExt)).Get("/feeds/categories/{slug}", d.handleCategoryFeed)
		v1.Get("/feeds/events", d.handleEventsDiscoveryFeed)
		v1.Get("/feeds/events/{marketRef}/catalog", d.handleEventCatalogFeed)
		v1.Get("/feeds/following", d.handleFollowingFeed)
		v1.With(searchLimiter.Middleware(ipExt)).Get("/feeds/custom/{feedKey}", d.handleCustomRulesetFeed)

		// 2. Enriched Merchant Profiles & In-App NIP-32 Tagging
		v1.Get("/merchants/{pubkey}", d.handleMerchantProfile)
		v1.With(payLimiter.Middleware(ipExt)).Post("/merchants/{pubkey}/tags", d.handlePublishMerchantTag)

		// 3. Authenticated Merchant Telemetry & Readiness Dashboard (NIP-98 configurable via NIP98_AUTH_ENABLED)
		v1.With(nip98.RequireMiddleware).Get("/merchant/me/telemetry", d.handleMerchantTelemetry)

		// 4. Unified Payment, Ruleset Discovery, Subscriber & ContextVM Rail
		v1.Get("/payments/discovery", d.handlePaymentDiscovery)
		v1.Get("/payments/ruleset", d.handleGetMonetizationRuleset)
		v1.With(payLimiter.Middleware(ipExt)).Get("/payments/status/{paymentHash}", d.handlePaymentStatus)
		v1.With(payLimiter.Middleware(ipExt)).Post("/webhooks/lnbits", d.handleLNBitsWebhook)

		v1.With(payLimiter.Middleware(ipExt)).Post("/subscriptions/upgrade", d.handleSubscriptionUpgrade)

		v1.With(payLimiter.Middleware(ipExt), d.gateCapability("wot:export", "wot_export", d.Cfg.WoTExportPriceSats)).
			Get("/pro/wot/export", d.handleProWoTExport)

		v1.With(payLimiter.Middleware(ipExt), d.gateCapability("feed:firehose", "feed_firehose", d.Cfg.FirehoseQueryPriceSats)).
			Get("/pro/feeds/firehose", d.handleProFirehose)

		v1.With(payLimiter.Middleware(ipExt)).
			Post("/placements/boost", d.handlePurchasePlacementBoost)
	})

	return r
}

// WrapRelayMux dispatches `/api/` requests directly to `apiRouter` so Khatru's outer wildcard
// `rs/cors` middleware cannot intercept `/api/v1/*` OPTIONS preflights or override `ALLOWED_APP_ORIGINS`.
func WrapRelayMux(relayHandler http.Handler, apiRouter http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if apiRouter != nil && (r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/")) {
			apiRouter.ServeHTTP(w, r)
			return
		}
		relayHandler.ServeHTTP(w, r)
	})
}

// gateCapability enforces the JSON-configured `access_mode` (`public`, `nip98_free`,
// `subscriber_only`, `subscriber_or_l402`, `l402_per_call`) and sets entitlement context.
func (d *Dependencies) gateCapability(capKey string, l402CapName string, fallbackPrice int64) func(http.Handler) http.Handler {
	return d.gateCapabilityForActor(capKey, l402CapName, fallbackPrice, "")
}

func (d *Dependencies) gateCapabilityForActor(capKey string, l402CapName string, fallbackPrice int64, requiredPubkey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pol, hasPol := d.Rules.Capability(capKey)
			if !hasPol {
				mode := rules.AccessPublic
				if fallbackPrice > 0 {
					mode = rules.AccessL402PerCall
				}
				pol = rules.CapabilityPolicy{Enabled: true, AccessMode: mode, PriceSats: fallbackPrice}
			}
			if !pol.Enabled {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "capability '" + capKey + "' is currently disabled in the active monetization ruleset",
				})
				return
			}

			priceSats := pol.PriceSats
			if priceSats <= 0 {
				priceSats = fallbackPrice
			}
			nip98PK, hasNIP98 := auth.GetNIP98Pubkey(r.Context())

			switch pol.AccessMode {
			case rules.AccessPublic:
				entitled := false
				grant := "public"
				if hasNIP98 {
					if ok, tier := d.Rules.IsSubscriberEntitled(r.Context(), d.DB, nip98PK, capKey); ok {
						entitled = true
						grant = "subscriber_entitlement:" + tier
					}
				}
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, entitled)
				ctx = context.WithValue(ctx, accessGrantCtxKey, grant)
				next.ServeHTTP(w, r.WithContext(ctx))

			case rules.AccessNIP98Free:
				if !hasNIP98 {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "NIP-98 authentication required for " + capKey})
					return
				}
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, true)
				ctx = context.WithValue(ctx, accessGrantCtxKey, "nip98_authenticated")
				next.ServeHTTP(w, r.WithContext(ctx))

			case rules.AccessSubscriberOnly:
				if !hasNIP98 {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "NIP-98 subscriber authentication required for " + capKey})
					return
				}
				ok, tier := d.Rules.IsSubscriberEntitled(r.Context(), d.DB, nip98PK, capKey)
				if !ok {
					writeJSON(w, http.StatusForbidden, map[string]string{"error": "active paid subscription required for " + capKey})
					return
				}
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, true)
				ctx = context.WithValue(ctx, accessGrantCtxKey, "subscriber_entitlement:"+tier)
				next.ServeHTTP(w, r.WithContext(ctx))

			case rules.AccessSubscriberOrL402:
				// 1. Active paid subscribers bypass per-call L402 invoices automatically
				if hasNIP98 {
					if ok, tier := d.Rules.IsSubscriberEntitled(r.Context(), d.DB, nip98PK, capKey); ok {
						ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, true)
						ctx = context.WithValue(ctx, accessGrantCtxKey, "subscriber_entitlement:"+tier)
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
				}
				// 2. Freemium preview mode when `free_max_limit > 0` and caller did not attach an L402 header
				authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
				hasL402Hdr := strings.HasPrefix(authHdr, "L402 ") || strings.HasPrefix(authHdr, "LSAT ")
				if !hasL402Hdr && pol.Delivery.FreeMaxLimit > 0 {
					ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, false)
					ctx = context.WithValue(ctx, accessGrantCtxKey, "freemium_preview")
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				// 3. Otherwise challenge/consume L402 Lightning payment
				if d.L402 == nil {
					writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Lightning L402 payment rail disabled"})
					return
				}
				d.L402.RequirePaymentForActor(priceSats, l402CapName, requiredPubkey)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
					ctx := context.WithValue(r2.Context(), paidOrEntitledCtxKey, true)
					ctx = context.WithValue(ctx, accessGrantCtxKey, "l402_paid")
					next.ServeHTTP(w2, r2.WithContext(ctx))
				})).ServeHTTP(w, r)

			case rules.AccessL402PerCall:
				if d.L402 == nil {
					writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Lightning L402 payment rail disabled"})
					return
				}
				d.L402.RequirePaymentForActor(priceSats, l402CapName, requiredPubkey)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
					ctx := context.WithValue(r2.Context(), paidOrEntitledCtxKey, true)
					ctx = context.WithValue(ctx, accessGrantCtxKey, "l402_paid")
					next.ServeHTTP(w2, r2.WithContext(ctx))
				})).ServeHTTP(w, r)

			default:
				next.ServeHTTP(w, r)
			}
		})
	}
}

func (d *Dependencies) handleHealth(w http.ResponseWriter, r *http.Request) {
	dbOK := false
	if d.DB != nil && d.DB.Ping(r.Context()) == nil {
		dbOK = true
	}
	provider := d.Cfg.LightningProvider
	if d.L402 != nil && d.L402.Backend() != nil {
		provider = d.L402.Backend().ProviderName()
	}
	var bsHealth any
	if d.BS != nil {
		bsHealth = d.BS.RelayHealthSummary()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"supabase_connected": dbOK,
		"lightning_provider": provider,
		"nip42_auth_enabled": d.Cfg.NIP42AuthEnabled,
		"nip42_auth_mode":    d.Cfg.NIP42AuthMode,
		"nip98_auth_enabled": d.Cfg.NIP98AuthEnabled,
		"contextvm_enabled":  d.Cfg.ContextVMEnabled,
		"brainstorm_relays":  bsHealth,
	})
}

// handleFavoritesFeed implements Conduit Favorites / Featured using Efraimidis-Spirakis
// weighted random sampling (-LN(RANDOM()) / weight) over WoT + Shopping Readiness weights.
func (d *Dependencies) handleFavoritesFeed(w http.ResponseWriter, r *http.Request) {
	loc := ResolveShopperLocation(r)
	limit := clampLimit(r.URL.Query().Get("limit"), 12, 48)
	minWoT := parseFloatOr(r.URL.Query().Get("min_wot"), d.Cfg.MinDiscoverWoT)
	isPaid, _ := r.Context().Value(paidOrEntitledCtxKey).(bool)
	grant, _ := r.Context().Value(accessGrantCtxKey).(string)

	products := d.queryWeightedProducts(r.Context(), loc.Country, minWoT, limit)
	products = d.Rules.ApplyProductPlacement(r.Context(), d.DB, "favorites", products, loc.Country)
	if pol, ok := d.Rules.Capability("feed:favorites"); ok {
		pol.Delivery.MinWoTScore = minWoT
		products = d.Rules.ApplyDeliveryRules(products, isPaid, pol)
	}
	if limit > 0 && len(products) > limit {
		products = products[:limit]
	}
	merchants := d.queryWeightedMerchants(r.Context(), loc.Country, minWoT, limit)
	events := d.queryDiscoveryEvents(r.Context(), false, "", limit)

	writeJSON(w, http.StatusOK, map[string]any{
		"access_grant":                grant,
		"shopper_location":            loc,
		"observer_pubkey":             d.Cfg.ConduitRootObserverPubkey,
		"non_reservable_display_only": true,
		"products":                    products,
		"merchants":                   merchants,
		"events":                      events,
	})
}

// handleSearchFeed implements Unified & Scoped Search across all 5 surfaces in Conduit Feeds V1 Scope:
// `all` (products + merchants groups), `products`, `merchants`, `events`, and `event_catalog`.
func (d *Dependencies) handleSearchFeed(w http.ResponseWriter, r *http.Request) {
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
	if observer == "me" {
		if authedPK, ok := auth.GetNIP98Pubkey(r.Context()); ok {
			observer = authedPK
		} else {
			observer = d.Cfg.ConduitRootObserverPubkey
		}
	} else if observer == "" {
		observer = d.Cfg.ConduitRootObserverPubkey
	} else if !nostr.IsValid32ByteHex(observer) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-hex observer pubkey"})
		return
	}
	minWoT := parseFloatOr(r.URL.Query().Get("min_wot"), d.Cfg.MinDiscoverWoT)
	limit := clampLimit(r.URL.Query().Get("limit"), 24, 100)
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
	res, err := d.BS.Search(r.Context(), brainstorm.SearchRequest{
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
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	resp := map[string]any{
		"scope":                       scope,
		"source":                      res.Source,
		"observer_pubkey":             res.ObserverPubkey,
		"shopper_location":            loc,
		"non_reservable_display_only": true,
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
	limit := clampLimit(r.URL.Query().Get("limit"), 24, 100)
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
	if (len(cachedCoords) == 0 || qFilter != "") && d.BS != nil {
		effectiveQuery := bsQuery
		if qFilter != "" {
			effectiveQuery = bsQuery + " " + qFilter
		}
		if searchRes, sErr := d.BS.Search(r.Context(), brainstorm.SearchRequest{
			Scope:   "category",
			Query:   effectiveQuery,
			Country: loc.Country,
			MinWoT:  minWoT,
			Limit:   limit,
		}); sErr == nil {
			cachedCoords = searchRes.Coordinates
			source = searchRes.Source
		}
	}

	products := d.hydrateProductsWithFoundationRules(r.Context(), cachedCoords, "", "", loc.Country, minWoT, limit)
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
	limit := clampLimit(r.URL.Query().Get("limit"), 20, 100)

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
	limit := clampLimit(r.URL.Query().Get("limit"), 30, 100)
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

// handleMerchantProfile serves Enriched Merchant Profiles with sparse fieldset selection (`?fields=...`)
// so checkout can fetch `?fields=shipping,payment` without loading the entire store payload.
func (d *Dependencies) handleMerchantProfile(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	pubkey := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "pubkey")))
	if !nostr.IsValid32ByteHex(pubkey) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-char hex pubkey"})
		return
	}

	fieldSet := parseFieldSet(r.URL.Query().Get("fields"))
	want := func(section string) bool {
		return len(fieldSet) == 0 || fieldSet[section]
	}

	var npub, name, displayName, about, picture, banner, website, nip05, lud16, linkedSocial *string
	var retPolicy, cancelPolicy, fulfillTerms *string
	var payPref string
	var nip05Ver, shopReady bool
	var cats, bsTags, areas, fulfillMethods []string
	var hoursBytes []byte
	var wotScore, readyScore float64
	var wotRank, wotFollowers int

	err := d.DB.QueryRow(r.Context(), `
		SELECT npub, name, display_name, about, picture, banner, website, nip05, nip05_verified,
		       lud16, payment_preference, linked_social_pubkey,
		       merchant_categories, brainstorm_tags, service_areas, supported_fulfillment,
		       return_policy, cancellation_policy, fulfillment_terms, opening_hours,
		       wot_score, wot_rank, wot_followers_count, merchant_shopping_ready, readiness_score
		FROM public.profiles
		WHERE pubkey = $1 AND policy_status = 'allowed'`, pubkey).
		Scan(
			&npub, &name, &displayName, &about, &picture, &banner, &website, &nip05, &nip05Ver,
			&lud16, &payPref, &linkedSocial,
			&cats, &bsTags, &areas, &fulfillMethods,
			&retPolicy, &cancelPolicy, &fulfillTerms, &hoursBytes,
			&wotScore, &wotRank, &wotFollowers, &shopReady, &readyScore,
		)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "merchant profile not found"})
		return
	}

	out := map[string]any{"pubkey": pubkey}

	if want("profile") {
		out["profile"] = map[string]any{
			"npub":                    npub,
			"name":                    name,
			"display_name":            displayName,
			"about":                   about,
			"picture":                 picture,
			"banner":                  banner,
			"website":                 website,
			"nip05":                   nip05,
			"nip05_verified":          nip05Ver,
			"linked_social_pubkey":    linkedSocial,
			"categories":              cats,
			"service_areas":           areas,
			"supported_fulfillment":   fulfillMethods,
			"merchant_shopping_ready": shopReady,
			"readiness_score":         readyScore,
		}
	}
	if want("payment") || want("profile") {
		out["payment"] = map[string]any{
			"lud16":              lud16,
			"payment_preference": payPref,
		}
	}
	if want("wot") {
		out["wot"] = map[string]any{
			"score":           wotScore,
			"rank":            wotRank,
			"followers_count": wotFollowers,
			"observer_pubkey": d.Cfg.ConduitRootObserverPubkey,
		}
	}
	if want("policies") {
		out["policies"] = map[string]any{
			"return_policy":       retPolicy,
			"cancellation_policy": cancelPolicy,
			"fulfillment_terms":   fulfillTerms,
		}
	}
	if want("hours") {
		var hrs any
		_ = json.Unmarshal(hoursBytes, &hrs)
		out["opening_hours"] = hrs
	}
	if want("tags") {
		out["brainstorm_tags"] = bsTags
	}
	if want("shipping") {
		sRows, sErr := d.DB.Query(r.Context(), `
			SELECT coordinate, d_tag, title, service, base_price_amount, base_price_currency,
			       carrier, countries, regions, duration_min, duration_max, duration_unit, pickup_location, geohash
			FROM public.shipping_options
			WHERE pubkey = $1 ORDER BY service ASC, base_price_amount ASC`, pubkey)
		var shipList []map[string]any
		if sErr == nil {
			for sRows.Next() {
				var coord, dTag, title, svc, curr string
				var price float64
				var carrier, pickupLoc, geo, durUnit *string
				var durMin, durMax *int
				var countries, regions []string
				if sRows.Scan(&coord, &dTag, &title, &svc, &price, &curr, &carrier, &countries, &regions, &durMin, &durMax, &durUnit, &pickupLoc, &geo) == nil {
					shipList = append(shipList, map[string]any{
						"coordinate":      coord,
						"d_tag":           dTag,
						"title":           title,
						"service":         svc,
						"base_price":      price,
						"currency":        curr,
						"carrier":         carrier,
						"countries":       countries,
						"regions":         regions,
						"duration_min":    durMin,
						"duration_max":    durMax,
						"duration_unit":   durUnit,
						"pickup_location": pickupLoc,
						"geohash":         geo,
					})
				}
			}
			sRows.Close()
		}
		out["shipping_options"] = shipList
	}
	if want("events") {
		eRows, eErr := d.DB.Query(r.Context(), `
			SELECT mb.market_coordinate, em.title, mb.occurrence_coordinate, occ.start_ts, occ.end_ts, occ.location, mb.handoff_mode, mb.pickup_label
			FROM public.merchant_booths mb
			JOIN public.event_markets em ON em.coordinate = mb.market_coordinate
			JOIN public.calendar_occurrences occ ON occ.coordinate = mb.occurrence_coordinate
			WHERE mb.merchant_pubkey = $1 AND mb.status = 'accepted' AND mb.terms_valid = TRUE
			ORDER BY occ.start_ts DESC LIMIT 20`, pubkey)
		var appearances []map[string]any
		if eErr == nil {
			for eRows.Next() {
				var mktCoord, mktTitle, occCoord, locStr string
				var sTS, eTS, handoff, pLabel any
				if eRows.Scan(&mktCoord, &mktTitle, &occCoord, &sTS, &eTS, &locStr, &handoff, &pLabel) == nil {
					appearances = append(appearances, map[string]any{
						"market_coordinate":     mktCoord,
						"market_title":          mktTitle,
						"occurrence_coordinate": occCoord,
						"start_ts":              sTS,
						"end_ts":                eTS,
						"location":              locStr,
						"handoff_mode":          handoff,
						"pickup_label":          pLabel,
					})
				}
			}
			eRows.Close()
		}
		out["event_appearances"] = appearances
	}
	if want("social") {
		var likes, comments, reposts, zaps int
		var zapSats int64
		_ = d.DB.QueryRow(r.Context(), `
			SELECT likes_count, comments_count, reposts_count, zaps_count, zaps_sats_total
			FROM public.social_signals WHERE target_key = $1`, pubkey).
			Scan(&likes, &comments, &reposts, &zaps, &zapSats)
		out["social_signals"] = map[string]any{
			"likes": likes, "comments": comments, "reposts": reposts, "zaps": zaps, "zap_sats": zapSats,
		}
	}

	writeJSON(w, http.StatusOK, out)
}

// handlePublishMerchantTag accepts a user-signed NIP-32 `kind: 1985` event to enrich store/product tags
// inside Conduit and relays it upstream to Brainstorm's tag relays.
func (d *Dependencies) handlePublishMerchantTag(w http.ResponseWriter, r *http.Request) {
	targetPK := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "pubkey")))
	if !nostr.IsValid32ByteHex(targetPK) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-char hex merchant pubkey"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var ev nostr.Event
	if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected signed NIP-32 kind:1985 event json (<=64KB)"})
		return
	}
	maxTags := 200
	if d.Cfg.MaxEventTags > 0 {
		maxTags = d.Cfg.MaxEventTags
	}
	if ev.Kind != domain.KindLabel || len(ev.Tags) > maxTags || len(ev.Content) > 64*1024 || !ev.CheckID() || !ev.VerifySignature() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid kind:1985 signature or excessive tags"})
		return
	}
	nowUnix := time.Now().Unix()
	if int64(ev.CreatedAt) > nowUnix+600 || int64(ev.CreatedAt) < nowUnix-365*86400 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind:1985 event timestamp out of acceptable range"})
		return
	}
	var hasLabel bool
	for _, t := range ev.Tags {
		if len(t) > 16 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tag tuple exceeds maximum element count"})
			return
		}
		for _, elem := range t {
			if len(elem) > 4096 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tag element exceeds 4096 bytes"})
				return
			}
		}
		if len(t) >= 2 && t[0] == "l" {
			lbl := strings.TrimSpace(t[1])
			if lbl != "" && len(lbl) <= 64 {
				hasLabel = true
			}
		}
	}
	if !hasLabel {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind:1985 event requires a non-empty l tag (<=64 chars)"})
		return
	}
	if nip98PK, ok := auth.GetNIP98Pubkey(r.Context()); ok && nip98PK != ev.PubKey.Hex() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "NIP-98 signer must match kind:1985 event author"})
		return
	}
	pTag := ev.Tags.Find("p")
	if len(pTag) < 2 || strings.ToLower(pTag[1]) != targetPK {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind:1985 p tag must match target merchant pubkey"})
		return
	}
	if d.DB != nil {
		var authorStatus string
		if d.DB.QueryRow(r.Context(), `SELECT policy_status FROM public.profiles WHERE pubkey = $1`, ev.PubKey.Hex()).Scan(&authorStatus) == nil && authorStatus == "blocked" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "account suspended under ACE Relay marketplace policy"})
			return
		}
	}
	if d.Store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "event store unavailable"})
		return
	}

	if err := d.Store.SaveEvent(r.Context(), ev); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	relayed := false
	if d.BS != nil {
		relayed = d.BS.RelayTagToBrainstorm(r.Context(), ev)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"status":                "stored",
		"event_id":              ev.ID.Hex(),
		"relayed_to_brainstorm": relayed,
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
	limit := clampLimit(r.URL.Query().Get("limit"), 24, 100)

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

func (d *Dependencies) handleMerchantTelemetry(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	pubkey, _ := auth.GetNIP98Pubkey(r.Context())

	var tier string
	var subExp *time.Time
	var capLimit, activeCount, readyCount int
	var wotScore, readyScore float64
	var hasProf, hasLud16, hasShip, shopReady bool

	err := d.DB.QueryRow(r.Context(), `
		SELECT p.subscription_tier, p.subscription_expires_at, p.active_listing_cap,
		       p.wot_score, p.readiness_score,
		       p.has_complete_profile, p.has_valid_lud16, p.has_shipping_or_pickup, p.merchant_shopping_ready,
		       (SELECT COUNT(*) FROM public.marketplace_listings ml WHERE ml.pubkey = p.pubkey AND ml.status = 'active'),
		       (SELECT COUNT(*) FROM public.marketplace_listings ml WHERE ml.pubkey = p.pubkey AND ml.status = 'active' AND ml.product_shopping_ready = TRUE)
		FROM public.profiles p
		WHERE p.pubkey = $1`, pubkey).
		Scan(&tier, &subExp, &capLimit, &wotScore, &readyScore, &hasProf, &hasLud16, &hasShip, &shopReady, &activeCount, &readyCount)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "profile not yet indexed on relay"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"pubkey": pubkey,
		"subscription": map[string]any{
			"tier":               tier,
			"expires_at":         subExp,
			"active_listings":    activeCount,
			"active_listing_cap": capLimit,
		},
		"shopping_readiness": map[string]any{
			"merchant_shopping_ready": shopReady,
			"readiness_score":         readyScore,
			"has_complete_profile":    hasProf,
			"has_valid_lud16":         hasLud16,
			"has_shipping_or_pickup":  hasShip,
			"ready_listings_count":    readyCount,
		},
		"visibility_health": map[string]any{
			"wot_score":              wotScore,
			"publish_eligible":       wotScore >= d.Cfg.MinPublishWoT,
			"discover_feed_eligible": wotScore >= d.Cfg.MinDiscoverWoT,
		},
	})
}

func (d *Dependencies) handlePaymentDiscovery(w http.ResponseWriter, r *http.Request) {
	var tools any
	if d.CtxVM != nil {
		tools = d.CtxVM.Tools()
	}
	ruleset, rulesSource := d.Rules.Snapshot()
	proPrice := d.Cfg.ProTierPriceSats
	if t, ok := ruleset.Tiers["pro"]; ok && t.PriceSats > 0 {
		proPrice = t.PriceSats
	} else if c, ok := ruleset.Capabilities["subscription:pro"]; ok && c.PriceSats > 0 {
		proPrice = c.PriceSats
	}
	wotPrice := d.Cfg.WoTExportPriceSats
	if c, ok := ruleset.Capabilities["wot:export"]; ok && c.PriceSats > 0 {
		wotPrice = c.PriceSats
	}
	firehosePrice := d.Cfg.FirehoseQueryPriceSats
	if c, ok := ruleset.Capabilities["feed:firehose"]; ok && c.PriceSats > 0 {
		firehosePrice = c.PriceSats
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lightning_provider": d.Cfg.LightningProvider,
		"ruleset_id":         ruleset.RulesetID,
		"ruleset_version":    ruleset.Version,
		"ruleset_source":     rulesSource,
		"l402": map[string]any{
			"subscription_pro_sats": proPrice,
			"wot_export_sats":       wotPrice,
			"firehose_query_sats":   firehosePrice,
			"endpoints": map[string]string{
				"subscription_upgrade": "POST /api/v1/subscriptions/upgrade",
				"wot_export":           "GET /api/v1/pro/wot/export",
				"firehose":             "GET /api/v1/pro/feeds/firehose",
				"custom_feeds":         "GET /api/v1/feeds/custom/{feedKey}",
				"placement_boost":      "POST /api/v1/placements/boost",
				"ruleset":              "GET /api/v1/payments/ruleset",
			},
		},
		"tiers":     ruleset.Tiers,
		"placement": ruleset.Placement,
		"contextvm": map[string]any{
			"enabled":              d.Cfg.ContextVMEnabled,
			"server_pubkey":        d.Cfg.RelayPubkey,
			"relay_ws":             d.Cfg.RelayServiceURL,
			"announce_relays":      d.Cfg.ContextVMAnnounceRelays,
			"announcement_kinds":   []int{11316, 11317},
			"transport_kind":       25910,
			"pmis":                 []string{"bitcoin-lightning-bolt11", "l402"},
			"payment_interactions": []string{"transparent", "explicit_gating"},
			"encryption_nip44_v2":  d.Cfg.ContextVMSupportEncryption,
			"capabilities":         tools,
		},
	})
}

func (d *Dependencies) handleGetMonetizationRuleset(w http.ResponseWriter, _ *http.Request) {
	ruleset, source := d.Rules.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"source":  source,
		"ruleset": ruleset,
	})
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

	d.gateCapability(capKey, "feed_custom_"+feedKey, pol.PriceSats)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
		loc := ResolveShopperLocation(r2)
		isPaid, _ := r2.Context().Value(paidOrEntitledCtxKey).(bool)
		grant, _ := r2.Context().Value(accessGrantCtxKey).(string)

		q := security.SanitizeSearchQuery(r2.URL.Query().Get("q"), 256)
		cat := security.SanitizeSearchQuery(strings.ToLower(r2.URL.Query().Get("category")), 64)
		prodFormat := strings.ToLower(strings.TrimSpace(r2.URL.Query().Get("format")))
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

		var products []map[string]any
		source := "supabase_ruleset_feed"
		if q != "" {
			var coords []string
			if d.BS != nil {
				searchLimit := limit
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
				products = d.hydrateProductsWithFormat(r2.Context(), coords, cat, "", prodFormat, loc.Country, minWoT, limit*2)
			}
			// When upstream NIP-50 search lacks format filtering and cuts off matching items, supplement from local format-filtered FTS
			if len(products) < limit {
				localMatches := d.queryLocalFormatMatchedProducts(r2.Context(), q, cat, prodFormat, loc.Country, minWoT, limit*2)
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
			products = d.hydrateProductsWithFormat(r2.Context(), nil, cat, "", prodFormat, loc.Country, minWoT, limit*2)
		}
		products = d.Rules.ApplyProductPlacementWithFilters(r2.Context(), d.DB, capKey, products, loc.Country, cat, prodFormat)
		products = d.Rules.ApplyDeliveryRules(products, isPaid, pol)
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

func (d *Dependencies) handlePaymentStatus(w http.ResponseWriter, r *http.Request) {
	if d.L402 == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "payment rail disabled"})
		return
	}
	hash := chi.URLParam(r, "paymentHash")
	st, err := d.L402.CheckOrPollSettlement(r.Context(), hash)
	if err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, payments.ErrInvalidPaymentHash):
			status = http.StatusBadRequest
		case errors.Is(err, payments.ErrUnknownPaymentChallenge):
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (d *Dependencies) handleLNBitsWebhook(w http.ResponseWriter, r *http.Request) {
	secret := strings.TrimSpace(r.Header.Get("X-Webhook-Secret"))
	if !payments.VerifyWebhookSecret(d.Cfg.LNBitsWebhookSecret, secret) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid X-Webhook-Secret header"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var payload struct {
		PaymentHash string `json:"payment_hash"`
		Preimage    string `json:"preimage"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid webhook payload"})
		return
	}
	hashLower := strings.ToLower(strings.TrimSpace(payload.PaymentHash))
	preLower := strings.ToLower(strings.TrimSpace(payload.Preimage))
	if !nostr.IsValid32ByteHex(hashLower) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-hex payment_hash"})
		return
	}

	// Defense in depth: never mark an invoice settled on webhook call alone unless either
	// (a) SHA256(preimage) == payment_hash, OR (b) live LookupInvoice against LNBits confirms settlement!
	verified := false
	if preLower != "" && payments.VerifyPreimageMatchesHash(preLower, hashLower) {
		verified = true
	} else if d.L402 != nil {
		if st, err := d.L402.CheckOrPollSettlement(r.Context(), hashLower); err == nil && st.Settled {
			verified = true
			if preLower == "" {
				preLower = st.Preimage
			}
		}
	}
	if !verified {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "webhook settlement could not be cryptographically or upstream verified"})
		return
	}

	if d.DB != nil {
		_, _ = d.DB.Exec(r.Context(), `
			UPDATE public.payment_challenges
			SET status = 'settled', preimage = NULLIF($2, ''), settled_at = COALESCE(settled_at, NOW())
			WHERE payment_hash = $1 AND status = 'pending'`, hashLower, preLower)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}

func (d *Dependencies) handleSubscriptionUpgrade(w http.ResponseWriter, r *http.Request) {
	if d.L402 == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Lightning L402 payment rail disabled"})
		return
	}

	// Peek body safely so `tier` and `pubkey` are validated BEFORE minting or consuming an L402 payment
	var rawBody []byte
	if r.Body != nil {
		var rErr error
		rawBody, rErr = io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024))
		if rErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(rawBody))
	}

	var body struct {
		Pubkey string `json:"pubkey"`
		Tier   string `json:"tier"`
	}
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request body"})
			return
		}
	}

	tierName := strings.ToLower(strings.TrimSpace(body.Tier))
	if tierName == "" {
		tierName = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("tier")))
	}
	if tierName == "" {
		tierName = "pro"
	}

	tierSpec, tierExists := d.Rules.Tier(tierName)
	if !tierExists || tierSpec.PriceSats <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown or non-purchasable subscription tier: " + tierName})
		return
	}
	if pol, hasCap := d.Rules.Capability("subscription:" + tierName); hasCap && !pol.Enabled {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "subscription tier '" + tierName + "' is disabled in ruleset"})
		return
	}

	// Resolve and validate target pubkey BEFORE calling RequirePaymentForActor so missing/invalid/mismatched
	// pubkeys can never mint unbound upgrade invoices or burn a paid L402 token!
	pk := strings.ToLower(strings.TrimSpace(body.Pubkey))
	if pk == "" {
		pk = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("pubkey")))
	}
	nip98PK, hasNIP98 := auth.GetNIP98Pubkey(r.Context())
	if pk == "" && hasNIP98 {
		pk = nip98PK
	}
	if pk == "" {
		pk = payments.PeekMacaroonPubkey(payments.ExtractL402AuthorizationToken(r))
	}
	if !nostr.IsValid32ByteHex(pk) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid 64-char hex pubkey required"})
		return
	}
	if hasNIP98 && pk != nip98PK {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "target pubkey does not match NIP-98 authenticated pubkey"})
		return
	}

	l402CapName := "subscription_" + tierName
	d.L402.RequirePaymentForActor(tierSpec.PriceSats, l402CapName, pk)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
		paymentHash, _ := payments.GetSettledPaymentHash(r2.Context())
		grantedSpec, err := d.Rules.GrantSubscriptionEntitlement(r2.Context(), d.DB, pk, tierName, "l402", paymentHash)
		if err != nil {
			writeJSON(w2, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}

		writeJSON(w2, http.StatusOK, map[string]any{
			"status":                "upgraded",
			"pubkey":                pk,
			"subscription_tier":     tierName,
			"active_listing_cap":    grantedSpec.ActiveListingCap,
			"entitled_capabilities": grantedSpec.EntitledCapabilities,
			"payment_hash":          paymentHash,
		})
	})).ServeHTTP(w, r)
}

func (d *Dependencies) handlePurchasePlacementBoost(w http.ResponseWriter, r *http.Request) {
	plPolicy := d.Rules.Placement()
	if !plPolicy.PromotedSlots.Enabled {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "promoted product placements are currently disabled in monetization_rules.json"})
		return
	}
	if pol, hasPol := d.Rules.Capability("placement:boost"); hasPol && !pol.Enabled {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "capability 'placement:boost' is currently disabled in the active monetization ruleset"})
		return
	}

	rawBody, rErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024))
	if rErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(rawBody))

	var body struct {
		Coordinate string `json:"coordinate"`
		FeedScope  string `json:"feed_scope"`
	}
	if err := json.Unmarshal(rawBody, &body); err != nil || !strings.HasPrefix(body.Coordinate, "30402:") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected 30402:<pubkey>:<d> product coordinate"})
		return
	}
	parts := strings.SplitN(body.Coordinate, ":", 3)
	if len(parts) != 3 || !nostr.IsValid32ByteHex(parts[1]) || strings.TrimSpace(parts[2]) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 30402 product coordinate"})
		return
	}
	merchPK := strings.ToLower(parts[1])
	coord := "30402:" + merchPK + ":" + parts[2]
	if nip98PK, hasNIP98 := auth.GetNIP98Pubkey(r.Context()); hasNIP98 && nip98PK != merchPK {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "NIP-98 authenticated pubkey does not match product merchant pubkey"})
		return
	}
	scope := strings.ToLower(strings.TrimSpace(body.FeedScope))
	if scope == "" {
		scope = "all"
	}

	// Enforce WoT safety floor & active listing check BEFORE minting or consuming any L402 boost payment
	if d.DB != nil {
		var wot float64
		var pStatus string
		if err := d.DB.QueryRow(r.Context(), `SELECT wot_score, policy_status FROM public.profiles WHERE pubkey = $1`, merchPK).Scan(&wot, &pStatus); err != nil || pStatus != "allowed" || wot < plPolicy.MinWoTForPlacement {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "merchant does not meet minimum Web of Trust requirement for placement boost"})
			return
		}
		var listingOK bool
		if err := d.DB.QueryRow(r.Context(), `
			SELECT EXISTS (
				SELECT 1 FROM public.marketplace_listings
				WHERE coordinate = $1 AND pubkey = $2 AND status = 'active' AND visibility <> 'hidden' AND policy_status = 'allowed'
			)`, coord, merchPK).Scan(&listingOK); err != nil || !listingOK {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "active allowed product listing not found for coordinate"})
			return
		}
	}

	boostPrice := plPolicy.PromotedSlots.BoostPriceSats
	if boostPrice <= 0 {
		boostPrice = 1000
	}

	d.gateCapabilityForActor("placement:boost", "placement_boost", boostPrice, merchPK)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
		hours := plPolicy.PromotedSlots.BoostDurationHours
		if hours <= 0 {
			hours = 24
		}
		label := plPolicy.PromotedSlots.DisclosureLabel
		if label == "" {
			label = "promoted"
		}
		paymentHash, _ := payments.GetSettledPaymentHash(r2.Context())
		var hashPtr *string
		if paymentHash != "" {
			hashPtr = &paymentHash
		}

		if d.DB != nil {
			_, err := d.DB.Exec(r2.Context(), `
				INSERT INTO public.paid_placements (
					target_coordinate, pubkey, feed_scope, placement_label, boost_multiplier,
					status, payment_hash, amount_sats_paid, starts_at, expires_at
				) VALUES (
					$1, $2, $3, $4, 1.25,
					'active', $5, $6, NOW(), NOW() + ($7 || ' hours')::interval
				)`, coord, merchPK, scope, label, hashPtr, boostPrice, strconv.Itoa(hours))
			if err != nil {
				writeJSON(w2, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		}

		writeJSON(w2, http.StatusCreated, map[string]any{
			"status":          "placement_active",
			"coordinate":      coord,
			"feed_scope":      scope,
			"placement_label": label,
			"duration_hours":  hours,
			"payment_hash":    paymentHash,
		})
	})).ServeHTTP(w, r)
}

func (d *Dependencies) handleProWoTExport(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	limit := clampLimit(r.URL.Query().Get("limit"), 100, 500)
	minWoT := parseFloatOr(r.URL.Query().Get("min_wot"), d.Cfg.MinDiscoverWoT)

	rows, err := d.DB.Query(r.Context(), `
		SELECT pubkey, npub, COALESCE(display_name, name, ''), nip05, wot_score, wot_rank,
		       wot_followers_count, merchant_shopping_ready, readiness_score
		FROM public.profiles
		WHERE policy_status = 'allowed' AND wot_score >= $1
		ORDER BY wot_score DESC, merchant_shopping_ready DESC, updated_at DESC
		LIMIT $2`, minWoT, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	var items []map[string]any
	for rows.Next() {
		var pk, name string
		var npub, nip05 *string
		var wot, readyScore float64
		var rank, followers int
		var ready bool
		if rows.Scan(&pk, &npub, &name, &nip05, &wot, &rank, &followers, &ready, &readyScore) == nil {
			items = append(items, map[string]any{
				"pubkey": pk, "npub": npub, "name": name, "nip05": nip05,
				"wot_score": wot, "wot_rank": rank, "followers": followers,
				"shopping_ready": ready, "readiness_score": readyScore,
			})
		}
	}
	grant, _ := r.Context().Value(accessGrantCtxKey).(string)
	writeJSON(w, http.StatusOK, map[string]any{"access_grant": grant, "count": len(items), "profiles": items})
}

func (d *Dependencies) handleProFirehose(w http.ResponseWriter, r *http.Request) {
	loc := ResolveShopperLocation(r)
	grant, _ := r.Context().Value(accessGrantCtxKey).(string)
	limit := clampLimit(r.URL.Query().Get("limit"), 100, 250)
	products := d.hydrateProductsWithFoundationRules(r.Context(), nil, "", "", loc.Country, d.Cfg.MinDiscoverWoT, limit)
	writeJSON(w, http.StatusOK, map[string]any{"access_grant": grant, "count": len(products), "products": products})
}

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
		WHERE ml.status = 'active'
		  AND ml.visibility <> 'hidden'
		  AND ml.policy_status = 'allowed'
		  AND p.policy_status = 'allowed'
		  AND p.wot_score >= $1
		  AND ($2 = '' OR '*' = ANY(ml.shippable_countries) OR $2 = ANY(ml.shippable_countries) OR cardinality(ml.shippable_countries) = 0)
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
		WHERE ml.status = 'active'
		  AND ml.visibility <> 'hidden'
		  AND ml.policy_status = 'allowed'
		  AND p.policy_status = 'allowed'
		  AND p.wot_score >= $1
		  AND ($2 = '' OR ml.search_tsv @@ websearch_to_tsquery('english', $2) OR ml.title ILIKE '%' || $6 || '%' ESCAPE '\')
		  AND ($3 = '' OR $3 = ANY(ml.categories))
		  AND ($4 = '' OR '*' = ANY(ml.shippable_countries) OR $4 = ANY(ml.shippable_countries) OR cardinality(ml.shippable_countries) = 0)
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
		WHERE ml.status = 'active'
		  AND ml.visibility <> 'hidden'
		  AND ml.policy_status = 'allowed'
		  AND p.policy_status = 'allowed'
		  AND p.wot_score >= $1
		  AND (cardinality($2::text[]) = 0 OR ml.coordinate = ANY($2::text[]))
		  AND ($3 = '' OR $3 = ANY(ml.categories))
		  AND ($4 = '' OR ml.pubkey = $4)
		  AND ($5 = '' OR '*' = ANY(ml.shippable_countries) OR $5 = ANY(ml.shippable_countries) OR cardinality(ml.shippable_countries) = 0)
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

func parseFieldSet(csv string) map[string]bool {
	csv = strings.TrimSpace(csv)
	if csv == "" {
		return nil
	}
	m := make(map[string]bool)
	for _, p := range strings.Split(csv, ",") {
		if f := strings.ToLower(strings.TrimSpace(p)); f != "" {
			m[f] = true
		}
	}
	return m
}

func clampLimit(raw string, def, max int) int {
	if v, err := strconv.Atoi(raw); err == nil && v > 0 {
		if v > max {
			return max
		}
		return v
	}
	return def
}

func clampOffset(raw string) int {
	if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
		return v
	}
	return 0
}

func parseFloatOr(raw string, fallback float64) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
		if v < 0 {
			return 0
		}
		if v > 1 {
			return 1
		}
		return v
	}
	return fallback
}

func nonNilStrs(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
