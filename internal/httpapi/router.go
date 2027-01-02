package httpapi

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/auth"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/contextvm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/payments"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/relay"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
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
	r.Use(nip98.FeedAppMiddleware)
	r.Use(auth.AppGateMiddleware(d.Cfg))
	r.Use(nip98.OptionalMiddleware)

	r.Route("/api/v1", func(v1 chi.Router) {
		v1.Get("/health", d.handleHealth)

		// 1. Marketplace Feeds (governed dynamically by JSON Monetization & Placement Ruleset)
		v1.With(d.gateCapability("feed:favorites", "feed_favorites", 5)).Get("/feeds/favorites", d.handleFavoritesFeed)
		v1.With(d.gateCapability("feed:favorites", "feed_favorites", 5)).Get("/feeds/featured", d.handleFavoritesFeed)
		v1.With(searchLimiter.Middleware(ipExt), d.gateSearchFeed).Get("/feeds/search", d.handleSearchFeed)
		v1.With(d.gateCapability("feed:categories", "feed_categories", 0)).Get("/feeds/categories", d.handleListCategories)
		v1.With(searchLimiter.Middleware(ipExt), d.gateCapability("feed:category_products", "feed_category_products", 2)).Get("/feeds/categories/{slug}", d.handleCategoryFeed)
		v1.With(d.gateCapability("feed:events", "feed_events", 2)).Get("/feeds/events", d.handleEventsDiscoveryFeed)
		v1.With(d.gateCapability("feed:event_catalog", "feed_event_catalog", 5)).Get("/feeds/events/{marketRef}/catalog", d.handleEventCatalogFeed)
		v1.With(d.gateCapability("feed:following", "feed_following", 2)).Get("/feeds/following", d.handleFollowingFeed)
		v1.With(searchLimiter.Middleware(ipExt)).Get("/feeds/custom/{feedKey}", d.handleCustomRulesetFeed)

		// 1b. Free Individual Record Lookups (§4.1–4.2)
		v1.With(d.gateCapability("lookup:product", "lookup_product", 0)).Get("/products/{coordinate}", d.handleProductLookup)
		v1.With(d.gateCapability("lookup:event", "lookup_event", 0)).Get("/events/{marketRef}", d.handleEventLookup)

		// 2. Basic (free) & Enriched (5 sats) Merchant Profiles + In-App NIP-32 Tagging
		v1.With(d.gateMerchantProfile).Get("/merchants/{pubkey}", d.handleMerchantProfile)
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
