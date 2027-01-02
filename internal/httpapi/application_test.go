package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

func TestFeedAppAuthentication(t *testing.T) {
	app, other := nostr.Generate(), nostr.Generate()
	t.Setenv("CONDUIT_FEED_APP_PUBKEYS", nip19.EncodeNpub(app.Public())+",invalid")
	cfg := config.Load()
	cfg.NIP98AuthEnabled = false
	cfg.ConduitAppAPIKeys = map[string]struct{}{"legacy": {}}
	cfg.MonetizationRulesPath = "../../config/monetization_rules.json"
	eng := rules.NewEngine(cfg)
	router := NewRouter(Dependencies{Cfg: cfg, Rules: eng})
	const feed = "https://example.com/api/v1/pro/feeds/firehose"
	proof := func(sk nostr.SecretKey, url string) string {
		ev := nostr.Event{Kind: domain.KindNIP98HTTPAuth, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", url}, {"method", "GET"}}}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(ev)
		return "Nostr " + base64.StdEncoding.EncodeToString(raw)
	}
	get := func(url, appProof string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("X-Conduit-App-Auth", appProof)
		req.Header.Set("X-Conduit-App-Key", "legacy")
		req.Header.Set("X-Dev-Pubkey", app.Public().Hex())
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("status=%d want %d: %s", res.Code, want, res.Body.String())
		}
	}
	// Legacy app secrets and development user identity never waive a fee.
	get(feed, "", 503)
	get(feed, proof(other, feed), 503)
	signed := proof(app, feed)
	get(feed+"?limit=1", signed, 401)
	get(feed, signed, 200)
	get(feed, signed, 401)
	if err := eng.LoadFromJSON([]byte(`{"capabilities":{"feed:firehose":{"enabled":false,"access_mode":"app_or_l402","price_sats":25}}}`), "test"); err != nil {
		t.Fatal(err)
	}
	get(feed+"?limit=2", proof(app, feed+"?limit=2"), 403)
}

func TestMarketplaceAPIPricingAndGating(t *testing.T) {
	app := nostr.Generate()
	t.Setenv("CONDUIT_FEED_APP_PUBKEYS", app.Public().Hex())
	cfg := config.Load()
	cfg.NIP98AuthEnabled = false
	cfg.SearchRateLimitPerMin = 600
	cfg.MonetizationRulesPath = "../../config/monetization_rules.json"
	eng := rules.NewEngine(cfg)
	router := NewRouter(Dependencies{Cfg: cfg, Rules: eng})

	proof := func(url string) string {
		ev := nostr.Event{Kind: domain.KindNIP98HTTPAuth, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", url}, {"method", "GET"}}}
		if err := ev.Sign(app); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(ev)
		return "Nostr " + base64.StdEncoding.EncodeToString(raw)
	}
	call := func(url string, withApp bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		if withApp {
			req.Header.Set("X-Conduit-App-Auth", proof(url))
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}

	// Paid 2-sat and 5-sat routes fail with 503 (L402 required, no Lightning backend)
	// when unauthenticated, and bypass payment when signed by Conduit Market's app key.
	paidRoutes := []string{
		"https://example.com/api/v1/feeds/search?q=coffee",
		"https://example.com/api/v1/feeds/search?scope=event_catalog&market=30409:abc:m1",
		"https://example.com/api/v1/feeds/categories/coffee",
		"https://example.com/api/v1/feeds/events",
		"https://example.com/api/v1/feeds/events/m1/catalog",
		"https://example.com/api/v1/feeds/favorites",
		"https://example.com/api/v1/feeds/featured",
	}
	for _, u := range paidRoutes {
		res := call(u, false)
		if res.Code != http.StatusServiceUnavailable || !strings.Contains(res.Body.String(), "L402") {
			t.Fatalf("unauthenticated %s: status=%d want 503 L402 challenge: %s", u, res.Code, res.Body.String())
		}
		appRes := call(u, true)
		if strings.Contains(appRes.Body.String(), "L402") || appRes.Code == http.StatusPaymentRequired || appRes.Code == http.StatusUnauthorized {
			t.Fatalf("app-authenticated %s should bypass L402: status=%d body=%s", u, appRes.Code, appRes.Body.String())
		}
	}

	// Merchant profile: basic is free (not L402-gated), enriched requires L402 or app waiver.
	pk := app.Public().Hex()
	basicURL := "https://example.com/api/v1/merchants/" + pk
	if res := call(basicURL, false); strings.Contains(res.Body.String(), "L402") || res.Code == http.StatusPaymentRequired {
		t.Fatalf("basic merchant profile should be free, got status=%d body=%s", res.Code, res.Body.String())
	}
	for _, suffix := range []string{"?view=enriched", "?fields=wot", "?fields=profile,tags", "?fields=events", "?fields=social", "?fields=readiness"} {
		u := basicURL + suffix
		if !isEnrichedMerchantProfileRequest(httptest.NewRequest(http.MethodGet, u, nil)) {
			t.Fatalf("expected %s to be classified as enriched", u)
		}
		res := call(u, false)
		if res.Code != http.StatusServiceUnavailable || !strings.Contains(res.Body.String(), "L402") {
			t.Fatalf("unauthenticated enriched %s: status=%d body=%s", u, res.Code, res.Body.String())
		}
		appRes := call(u, true)
		if strings.Contains(appRes.Body.String(), "L402") || appRes.Code == http.StatusPaymentRequired || appRes.Code == http.StatusUnauthorized {
			t.Fatalf("app-authenticated enriched %s should bypass L402: status=%d body=%s", u, appRes.Code, appRes.Body.String())
		}
	}

	// Free routes never hit L402.
	for _, u := range []string{
		"https://example.com/api/v1/feeds/categories",
		"https://example.com/api/v1/products/30402:" + pk + ":item1",
		"https://example.com/api/v1/events/m1",
	} {
		if res := call(u, false); strings.Contains(res.Body.String(), "L402") || res.Code == http.StatusPaymentRequired {
			t.Fatalf("free route %s unexpectedly hit L402: status=%d body=%s", u, res.Code, res.Body.String())
		}
	}

	// Payment discovery advertises §4.1 marketplace_api_sats schedule.
	discRes := call("https://example.com/api/v1/payments/discovery", false)
	if discRes.Code != http.StatusOK {
		t.Fatalf("discovery status=%d body=%s", discRes.Code, discRes.Body.String())
	}
	var disc struct {
		L402 struct {
			MarketplaceAPISats map[string]int64 `json:"marketplace_api_sats"`
		} `json:"l402"`
	}
	if err := json.Unmarshal(discRes.Body.Bytes(), &disc); err != nil {
		t.Fatal(err)
	}
	wantPrices := map[string]int64{
		"feed:categories":            0,
		"merchant:profile":           0,
		"lookup:product":             0,
		"lookup:event":               0,
		"feed:search":                2,
		"feed:events":                2,
		"feed:category_products":     2,
		"feed:following":             2,
		"feed:favorites":             5,
		"feed:event_catalog":         5,
		"merchant:profile_enriched":  5,
		"wot:export":                 10,
		"feed:custom:verified_ready": 15,
		"feed:firehose":              25,
	}
	for k, want := range wantPrices {
		if got, ok := disc.L402.MarketplaceAPISats[k]; !ok || got != want {
			t.Fatalf("discovery pricing[%s]=%d (ok=%v), want %d", k, got, ok, want)
		}
	}

	// §4.5 Shopping-ready free sample: rejects search/category/format/offset, allows country-only.
	for _, bad := range []string{
		"https://example.com/api/v1/feeds/custom/verified_ready?q=mug",
		"https://example.com/api/v1/feeds/custom/verified_ready?category=art",
		"https://example.com/api/v1/feeds/custom/verified_ready?format=physical",
		"https://example.com/api/v1/feeds/custom/verified_ready?offset=5",
	} {
		if res := call(bad, false); res.Code != http.StatusBadRequest {
			t.Fatalf("free sample with disallowed filter %s: status=%d want 400: %s", bad, res.Code, res.Body.String())
		}
	}
	sampleRes := call("https://example.com/api/v1/feeds/custom/verified_ready?country=US", false)
	if sampleRes.Code != http.StatusOK {
		t.Fatalf("free sample country-only: status=%d want 200: %s", sampleRes.Code, sampleRes.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(sampleRes.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["source"] != "cached_free_sample" {
		t.Fatalf("expected cached_free_sample source, got %v", payload["source"])
	}
}

func TestCapCombined(t *testing.T) {
	makeItems := func(n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = map[string]any{"id": i}
		}
		return out
	}
	p, m := capCombined(makeItems(20), makeItems(20), 24)
	if len(p)+len(m) != 24 || len(p) == 0 || len(m) == 0 {
		t.Fatalf("got %d products + %d merchants, want 24 combined with both non-empty", len(p), len(m))
	}
	p2, m2 := capCombined(makeItems(40), makeItems(30), 48)
	if len(p2)+len(m2) != 48 {
		t.Fatalf("got %d combined, want 48", len(p2)+len(m2))
	}
}
