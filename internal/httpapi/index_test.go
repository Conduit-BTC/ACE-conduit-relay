package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	relaypkg "github.com/Conduit-BTC/ACE-conduit-relay/internal/relay"
)

func testIndexConfig() *config.Config {
	return &config.Config{
		RelayName:        "ACE Relay Test",
		RelayDescription: "Test commerce relay",
		RelayServiceURL:  "wss://relay.example",
		RelayPubkey:      strings.Repeat("ab", 32),
		NIP42AuthEnabled: true,
		NIP42AuthMode:    "giftwrap",
		NIP98AuthEnabled: true,
		MaxEventTags:     50,
	}
}

func TestBrowserIndexHandler(t *testing.T) {
	cfg := testIndexConfig()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	rr := httptest.NewRecorder()

	NewBrowserIndexHandler(cfg).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected HTML content type, got %q", ct)
	}
	if csp := rr.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("expected restrictive CSP, got %q", csp)
	}

	body := rr.Body.String()
	for _, want := range []string{
		"ACE Relay Test",
		"REST API quick links",
		"/api/v1/health",
		"/api/v1/payments/discovery",
		"Accepted Nostr event kinds",
		">30402<",
		">31925<",
		"kind: 1</code> social notes are not accepted",
		"Brainstorm Web-of-Trust minimums",
		"href=\"/docs/\"",
		"href=\"/docs/openapi.json\"",
		"href=\"/docs/#websocket\"",
		"href=\"/docs/#authentication\"",
		"href=\"/favicon.ico\"",
		"href=\"/favicon.svg\"",
		"src=\"/logo.svg\"",
		"class=\"topbar\"",
		"class=\"hero-card\"",
		"Machine-readable OpenAPI document",
		"NIP-42 · giftwrap",
		"--primary: #bb00ff",
		"--bg: #05001d",
		"theme-color\" content=\"#05001d",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected index page to contain %q", want)
		}
	}
	for _, unwanted := range []string{"github.com", "API_AND_WEBSOCKET_SPEC.md", "ace-conduit-relay.exe.xyz:3334", "#71d6ff", "#090d14", "data:image/svg+xml"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("index page must not contain %q", unwanted)
		}
	}
}

func TestBrowserIndexDoesNotInterceptNIP11OrWebSocket(t *testing.T) {
	cfg := testIndexConfig()
	store := &relaypkg.PostgresStore{}
	rl := relaypkg.NewKhatruRelay(cfg, nil, store, nil, nil)
	rl.Router().Handle("/docs/", NewDocsHandler(cfg))
	rl.Router().Handle("/favicon.svg", NewFaviconHandler())
	rl.Router().Handle("/favicon.ico", NewFaviconHandler())
	rl.Router().Handle("/logo.svg", NewLogoHandler())
	rl.Router().Handle("/", NewBrowserIndexHandler(cfg))
	rootHandler := WithAcceptVaryMiddleware(cfg, rl)

	nip11Req := httptest.NewRequest(http.MethodGet, "http://relay.example/", nil)
	nip11Req.Header.Set("Accept", "application/nostr+json")
	nip11RR := httptest.NewRecorder()
	rootHandler.ServeHTTP(nip11RR, nip11Req)
	if nip11RR.Code != http.StatusOK {
		t.Fatalf("expected NIP-11 200, got %d", nip11RR.Code)
	}
	if ct := nip11RR.Header().Get("Content-Type"); !strings.Contains(ct, "application/nostr+json") {
		t.Fatalf("expected NIP-11 content type, got %q", ct)
	}
	if vary := strings.Join(nip11RR.Header().Values("Vary"), ","); !strings.Contains(vary, "Accept") {
		t.Fatalf("expected Vary: Accept on NIP-11 response, got %q", vary)
	}
	var info map[string]any
	if err := json.Unmarshal(nip11RR.Body.Bytes(), &info); err != nil {
		t.Fatalf("NIP-11 response is not JSON: %v", err)
	}
	if info["name"] != cfg.RelayName {
		t.Fatalf("unexpected NIP-11 payload: %+v", info)
	}
	if info["software"] != "https://relay.example/docs/" {
		t.Fatalf("expected self-hosted software documentation URL, got %+v", info["software"])
	}

	browserReq := httptest.NewRequest(http.MethodGet, "http://relay.example/", nil)
	browserReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	browserRR := httptest.NewRecorder()
	rootHandler.ServeHTTP(browserRR, browserReq)
	if browserRR.Code != http.StatusOK || !strings.Contains(browserRR.Body.String(), "Accepted Nostr event kinds") {
		t.Fatalf("expected browser index HTML, got status=%d body=%q", browserRR.Code, browserRR.Body.String())
	}
	if vary := strings.Join(browserRR.Header().Values("Vary"), ","); !strings.Contains(vary, "Accept") {
		t.Fatalf("expected Vary: Accept on browser HTML response, got %q", vary)
	}

	docsReq := httptest.NewRequest(http.MethodGet, "http://relay.example/docs/", nil)
	docsRR := httptest.NewRecorder()
	rl.ServeHTTP(docsRR, docsReq)
	if docsRR.Code != http.StatusOK || !strings.Contains(docsRR.Body.String(), "Endpoint reference") {
		t.Fatalf("expected self-hosted docs HTML through relay mux, got status=%d body=%q", docsRR.Code, docsRR.Body.String())
	}

	faviconReq := httptest.NewRequest(http.MethodGet, "http://relay.example/favicon.svg", nil)
	faviconRR := httptest.NewRecorder()
	rl.ServeHTTP(faviconRR, faviconReq)
	if faviconRR.Code != http.StatusOK || !strings.Contains(faviconRR.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("expected favicon through relay mux, got status=%d content-type=%q", faviconRR.Code, faviconRR.Header().Get("Content-Type"))
	}

	logoReq := httptest.NewRequest(http.MethodGet, "http://relay.example/logo.svg", nil)
	logoRR := httptest.NewRecorder()
	rl.ServeHTTP(logoRR, logoReq)
	if logoRR.Code != http.StatusOK || !strings.Contains(logoRR.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("expected logo through relay mux, got status=%d content-type=%q", logoRR.Code, logoRR.Header().Get("Content-Type"))
	}

	server := httptest.NewServer(rl)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := nostr.RelayConnect(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nostr.RelayOptions{})
	if err != nil {
		t.Fatalf("WebSocket connect failed after installing browser index: %v", err)
	}
	client.Close()
}

func TestAcceptedMarketplaceKindsExposeCommerceAllowlist(t *testing.T) {
	infos := relaypkg.AcceptedMarketplaceKinds()
	seen := make(map[int]bool, len(infos))
	for _, info := range infos {
		seen[int(info.Kind)] = true
	}
	for _, kind := range []int{0, 3, 4, 5, 13, 14, 15, 16, 17, 1059, 1985, 9734, 9735, 10002, 10050, 10063, 11316, 11317, 13194, 23194, 23195, 24133, 25910, 30078, 30382, 30402, 30405, 30406, 30409, 30410, 31922, 31923, 31924, 31925, 31989, 31990} {
		if !seen[kind] {
			t.Fatalf("expected kind %d in exported allowlist", kind)
		}
	}
	if seen[1] {
		t.Fatalf("general social kind 1 must remain outside the commerce allowlist")
	}
	if seen[22242] || seen[24242] {
		t.Fatalf("auth credential kinds 22242 and 24242 must remain outside the EVENT publish allowlist")
	}
}

func TestHydrateCategoryProducts_EmptyCandidateSetReturnsEmpty(t *testing.T) {
	deps := &Dependencies{}
	if got := deps.hydrateCategoryProducts(context.Background(), nil, "oolong", "US", 0.02, 24); len(got) != 0 {
		t.Fatalf("expected empty category candidate set to return 0 products, got %d", len(got))
	}
	if got := deps.hydrateCategoryProducts(context.Background(), []string{}, "", "US", 0.02, 24); len(got) != 0 {
		t.Fatalf("expected empty category candidate slice to return 0 products, got %d", len(got))
	}
}

func TestCategoryKeywordWholeTokenMatching_RejectsSubstringCollisions(t *testing.T) {
	pantryTerms := []string{"coffee", "beans", "espresso", "roast", "tea", "honey", "cacao"}
	if strings.Contains(strings.ToUpper(categorySQLMembershipClause), "ILIKE") {
		t.Fatalf("categorySQLMembershipClause must not use substring ILIKE: %s", categorySQLMembershipClause)
	}
	if !strings.Contains(categorySQLMembershipClause, "lower(btrim(cat)) = lower(btrim(kw))") ||
		!strings.Contains(categorySQLMembershipClause, "cat_tok = lower(btrim(kw))") {
		t.Fatalf("categorySQLMembershipClause must lowercase kw when comparing normalized category tags: %s", categorySQLMembershipClause)
	}
	if matchesCategoryKeywordsWholeToken("Ribeye Steak Grass Fed", []string{"beef", "meat"}, pantryTerms) {
		t.Fatalf("'Ribeye Steak' must NOT match 'tea' category keyword as a substring")
	}
	if !matchesCategoryKeywordsWholeToken("High Mountain Oolong Tea", nil, pantryTerms) {
		t.Fatalf("expected 'High Mountain Oolong Tea' to match 'tea' whole token")
	}
	if !matchesCategoryKeywordsWholeToken("Yixing Clay Gaiwan", []string{"loose-leaf-tea"}, pantryTerms) {
		t.Fatalf("expected normalized category tag 'loose-leaf-tea' to match 'tea' token")
	}
	if !matchesCategoryKeywordsWholeToken("Signing Device", []string{"coldcard"}, []string{"Coldcard", "Jade", "SeedSigner"}) {
		t.Fatalf("expected lowercase 'coldcard' category tag to match mixed-case 'Coldcard' category keyword")
	}

	// When DATABASE_URL is available, execute categorySQLMembershipClause directly against PostgreSQL
	// to verify lowercase tag 'coldcard' matches capitalized keyword 'Coldcard' and 'Ribeye Steak' rejects 'tea'.
	if dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL")); dbURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		pool, err := db.NewPool(ctx, &config.Config{DatabaseURL: dbURL, DBPoolMode: "transaction", DBMaxConns: 4})
		if err != nil {
			t.Fatalf("NewPool failed: %v", err)
		}
		defer pool.Close()

		evalSQL := `
			WITH sample(coordinate, search_tsv, categories, p1, p3, p4, p5, p6) AS (
				VALUES ($8::text, to_tsvector('english', $9::text), $10::text[], $1::float8, $3::text, $4::text, $5::text, $6::int)
			)
			SELECT ` + categorySQLMembershipClause + `
			FROM sample AS ml`

		var coldcardMatched bool
		if err := pool.QueryRow(ctx, evalSQL,
			0.0, []string{}, "", "signing device", "%signing device%", 24,
			[]string{"Coldcard", "Jade", "SeedSigner"},
			"30402:test:signing-device", "Signing Device", []string{"coldcard"},
		).Scan(&coldcardMatched); err != nil {
			t.Fatalf("PostgreSQL categorySQLMembershipClause query failed: %v", err)
		}
		if !coldcardMatched {
			t.Fatalf("PostgreSQL categorySQLMembershipClause failed to match lowercase tag 'coldcard' against mixed-case keyword 'Coldcard'")
		}

		var steakMatched bool
		if err := pool.QueryRow(ctx, evalSQL,
			0.0, []string{}, "", "steak", "%steak%", 24,
			[]string{"coffee", "beans", "espresso", "roast", "tea", "honey", "cacao"},
			"30402:test:ribeye", "Ribeye Steak", []string{"beef"},
		).Scan(&steakMatched); err != nil {
			t.Fatalf("PostgreSQL categorySQLMembershipClause steak check failed: %v", err)
		}
		if steakMatched {
			t.Fatalf("PostgreSQL categorySQLMembershipClause falsely matched 'Ribeye Steak' for 'tea'")
		}

		// Also verify merchant + product country eligibility SQL parity on PostgreSQL for
		// worldwide (US domestic + intl fallback) and international_only (disabled US domestic + CA) policies.
		merchParitySQL := `
			SELECT (
				SELECT (` + strings.ReplaceAll(strings.ReplaceAll(
			`($1 = '' OR EXISTS (SELECT 1 FROM (VALUES ($2::text[])) AS ml_cov(shippable_countries) WHERE NOT (('!' || $1) = ANY(ml_cov.shippable_countries)) AND ('*' = ANY(ml_cov.shippable_countries) OR $1 = ANY(ml_cov.shippable_countries) OR cardinality(ml_cov.shippable_countries) = 0)) OR EXISTS (SELECT 1 FROM unnest($3::text[]) AS area WHERE area = '*' OR upper(btrim(area)) = $1))`,
			"\n", " "), "\t", " ") + `)
			)`
		var caVisibleWorldwide, usVisibleIntlOnly, caVisibleIntlOnly, usVisibleDeclaredArea bool
		if err := pool.QueryRow(ctx, merchParitySQL, "CA", []string{"*"}, []string{"US"}).Scan(&caVisibleWorldwide); err != nil || !caVisibleWorldwide {
			t.Fatalf("expected worldwide policy merchant (even with US in service_areas) to be visible in CA: err=%v ok=%v", err, caVisibleWorldwide)
		}
		if err := pool.QueryRow(ctx, merchParitySQL, "CA", []string{"*", "!US"}, []string{}).Scan(&caVisibleIntlOnly); err != nil || !caVisibleIntlOnly {
			t.Fatalf("expected international_only policy merchant to be visible in CA: err=%v ok=%v", err, caVisibleIntlOnly)
		}
		if err := pool.QueryRow(ctx, merchParitySQL, "US", []string{"*", "!US"}, []string{}).Scan(&usVisibleIntlOnly); err != nil || usVisibleIntlOnly {
			t.Fatalf("expected international_only policy merchant without declared US service_area to be hidden in US: err=%v ok=%v", err, usVisibleIntlOnly)
		}
		if err := pool.QueryRow(ctx, merchParitySQL, "US", []string{"*", "!US"}, []string{"US"}).Scan(&usVisibleDeclaredArea); err != nil || !usVisibleDeclaredArea {
			t.Fatalf("expected separately declared profile service_area US to remain visible in US: err=%v ok=%v", err, usVisibleDeclaredArea)
		}
	}
}

func TestMerchantShippingCalculatedVsFreeFlatAndEffectiveQuota(t *testing.T) {
	policyConstraints := []byte(`{"pricing_mode":"calculated","conduit_shipping_policy":["2","{\"version\":2,\"currency\":\"SATS\",\"domestic\":{\"rules\":[{\"country\":\"US\",\"bands\":[{\"maxWeightGrams\":5000,\"priceMinor\":5000}]}]}}"]}`)
	calcItem := buildMerchantShippingOptionItem(
		"30406:abc:conduit-shipping-policy", "conduit-shipping-policy", "Standard shipping", "standard",
		0, "SATS", nil, []string{"US"}, nil, nil, nil, nil, nil, nil, policyConstraints,
	)
	if calcItem["pricing_mode"] != "calculated" || calcItem["base_price"] != nil {
		t.Fatalf("expected calculated shipping option with nil base_price, got mode=%v base_price=%v", calcItem["pricing_mode"], calcItem["base_price"])
	}
	if calcItem["shipping_policy"] == nil || calcItem["constraints"] == nil {
		t.Fatalf("expected calculated shipping option to expose shipping_policy and constraints")
	}

	freeItem := buildMerchantShippingOptionItem(
		"30406:abc:free-pickup", "free-pickup", "Free pickup", "pickup",
		0, "SATS", nil, []string{"US"}, nil, nil, nil, nil, nil, nil, []byte(`{}`),
	)
	if freeItem["pricing_mode"] != "flat" || freeItem["base_price"] != float64(0) {
		t.Fatalf("expected explicit free flat shipping to keep base_price=0, got mode=%v base_price=%v", freeItem["pricing_mode"], freeItem["base_price"])
	}

	now := time.Now()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	if tier, capVal := effectiveMerchantQuota("free", 10, nil, 25, now); tier != "free" || capVal != 25 {
		t.Fatalf("expected legacy free profile cap=10 to resolve to (free, 25), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := effectiveMerchantQuota("pro", 250, &past, 25, now); tier != "free" || capVal != 25 {
		t.Fatalf("expected expired pro profile to resolve to (free, 25), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := effectiveMerchantQuota("pro", 250, &future, 25, now); tier != "pro" || capVal != 250 {
		t.Fatalf("expected active pro profile to preserve (pro, 250), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := effectiveMerchantQuota("starter", 15, &future, 25, now); tier != "starter" || capVal != 15 {
		t.Fatalf("expected active paid tier with cap below free tier to preserve (starter, 15), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := effectiveMerchantQuota("restricted", 0, &future, 25, now); tier != "restricted" || capVal != 0 {
		t.Fatalf("expected active zero-cap paid tier to preserve (restricted, 0), got (%s, %d)", tier, capVal)
	}
}
