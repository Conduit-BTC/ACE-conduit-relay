package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/payments"
	relaypkg "github.com/Conduit-BTC/ACE-conduit-relay/internal/relay"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

type stubRouterLightning struct {
	mu           sync.Mutex
	lastPreimage string
	lastHash     string
}

func (s *stubRouterLightning) ProviderName() string { return "lnbits" }

func (s *stubRouterLightning) CreateInvoice(_ context.Context, _ int64, _ string, expirySec int) (*payments.InvoiceResult, error) {
	pre := make([]byte, 32)
	_, _ = rand.Read(pre)
	sum := sha256.Sum256(pre)
	s.mu.Lock()
	s.lastPreimage = hex.EncodeToString(pre)
	s.lastHash = hex.EncodeToString(sum[:])
	hash := s.lastHash
	s.mu.Unlock()
	return &payments.InvoiceResult{
		Bolt11:      "lnbc210u1proutertest",
		PaymentHash: hash,
		ExpiresAt:   time.Now().Unix() + int64(expirySec),
	}, nil
}

func (s *stubRouterLightning) LookupInvoice(_ context.Context, paymentHash string) (*payments.InvoiceStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if paymentHash != s.lastHash {
		return nil, payments.ErrUnknownPaymentChallenge
	}
	return &payments.InvoiceStatus{Settled: true, Preimage: s.lastPreimage, AmountSats: 11111, PaymentHash: paymentHash}, nil
}

func (s *stubRouterLightning) Preimage() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPreimage
}

func TestWrapRelayMuxPreservesRestrictedOriginOnAPIAndPreflight(t *testing.T) {
	cfg := &config.Config{
		RelayName:             "ACE Relay CORS Test",
		RelayServiceURL:       "wss://relay.example",
		AllowedAppOrigins:     []string{"https://shop.conduit.market"},
		HTTPRateLimitPerMin:   120,
		SearchRateLimitPerMin: 60,
	}
	rl := relaypkg.NewKhatruRelay(cfg, nil, &relaypkg.PostgresStore{}, nil, nil)
	apiRouter := NewRouter(Dependencies{Cfg: cfg})
	rl.Router().Handle("/api/", apiRouter)
	wrapped := WrapRelayMux(rl, apiRouter)

	// 1. Disallowed origin OPTIONS preflight on /api/v1/* must NOT receive Khatru's wildcard Access-Control-Allow-Origin: *
	evilPreflight := httptest.NewRequest(http.MethodOptions, "http://relay.example/api/v1/feeds/search", nil)
	evilPreflight.Header.Set("Origin", "https://evil.example")
	evilPreflight.Header.Set("Access-Control-Request-Method", "GET")
	recEvil := httptest.NewRecorder()
	wrapped.ServeHTTP(recEvil, evilPreflight)
	if got := recEvil.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("SECURITY FAILURE: OPTIONS preflight leaked Access-Control-Allow-Origin=%q for disallowed origin", got)
	}

	// 2. Allowed origin receives exact echo on OPTIONS and GET
	goodGet := httptest.NewRequest(http.MethodGet, "http://relay.example/api/v1/health", nil)
	goodGet.Header.Set("Origin", "https://shop.conduit.market")
	recGood := httptest.NewRecorder()
	wrapped.ServeHTTP(recGood, goodGet)
	if got := recGood.Header().Get("Access-Control-Allow-Origin"); got != "https://shop.conduit.market" {
		t.Fatalf("expected allowed origin header, got %q", got)
	}
}

func TestUpgradeAndBoostRejectInvalidRequestsBeforeBurningL402Tokens(t *testing.T) {
	cfg := &config.Config{
		RelayName: "ACE Payment Guard Test", NIP98AuthEnabled: true,
		RelayServiceURL:        "wss://relay.example",
		AllowedAppOrigins:      []string{"*"},
		L402SecretKey:          "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		L402InvoiceTTL:         15 * time.Minute,
		ArtisanTierPriceSats:   11111,
		WoTExportPriceSats:     10,
		FirehoseQueryPriceSats: 25,
		PaymentRateLimitPerMin: 60,
		HTTPRateLimitPerMin:    120,
	}
	ln := &stubRouterLightning{}
	l402Svc := payments.NewL402Service(cfg, nil, ln)
	rulesEng := rules.NewEngine(cfg)
	_ = rulesEng.LoadFromJSON([]byte(`{
		"ruleset_id": "custom-price-v2",
		"version": 2,
		"tiers": {
			"artisan": {"display_name": "Artisan", "price_sats": 33000, "duration_days": 30, "active_listing_cap": 250}
		},
		"capabilities": {
			"wot:export": {"enabled": true, "access_mode": "app_or_l402", "price_sats": 42},
			"placement:boost": {"enabled": true, "access_mode": "l402_per_call", "price_sats": 1000}
		},
		"placement": {
			"promoted_slots": {"enabled": false, "boost_price_sats": 1000}
		}
	}`), "test")

	router := NewRouter(Dependencies{Cfg: cfg, L402: l402Svc, Rules: rulesEng})

	// 1. /api/v1/payments/discovery must reflect live ruleset prices (33000 / 42), not stale .env defaults
	discRec := httptest.NewRecorder()
	router.ServeHTTP(discRec, httptest.NewRequest(http.MethodGet, "/api/v1/payments/discovery", nil))
	var disc map[string]any
	_ = json.Unmarshal(discRec.Body.Bytes(), &disc)
	l402Map := disc["l402"].(map[string]any)
	if int64(l402Map["subscription_artisan_sats"].(float64)) != 33000 || int64(l402Map["wot_export_sats"].(float64)) != 42 {
		t.Fatalf("expected discovery to report live ruleset prices 33000/42, got %+v", l402Map)
	}

	// 2. /api/v1/subscriptions/upgrade without pubkey MUST return 400 BEFORE minting an unbound 402 invoice
	noPKRec := httptest.NewRecorder()
	router.ServeHTTP(noPKRec, httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade", bytes.NewReader([]byte(`{}`))))
	if noPKRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when pubkey missing on /subscriptions/upgrade, got %d", noPKRec.Code)
	}

	// 3. Valid paid L402 token presented with a mismatched body pubkey MUST fail WITHOUT burning the token
	merchSK := nostr.Generate()
	merchPK := merchSK.Public().Hex()
	otherSK := nostr.Generate()
	otherPK := otherSK.Public().Hex()
	bundle, err := l402Svc.MintChallenge(context.Background(), "l402", "subscription_artisan", 33000, merchPK, "", "")
	if err != nil {
		t.Fatalf("MintChallenge failed: %v", err)
	}
	token := bundle.MacaroonB64 + ":" + ln.Preimage()

	mismatchReq := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade", bytes.NewReader([]byte(`{"pubkey":"`+otherPK+`"}`)))
	mismatchReq.Header.Set("Authorization", "L402 "+token)
	sum := sha256.Sum256([]byte(`{"pubkey":"` + otherPK + `"}`))
	otherProof := nostr.Event{Kind: 27235, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"method", "POST"}, {"u", "http://example.com/api/v1/subscriptions/upgrade"}, {"payload", hex.EncodeToString(sum[:])}}}
	if err := otherProof.Sign(otherSK); err != nil {
		t.Fatal(err)
	}
	otherRaw, _ := json.Marshal(otherProof)
	mismatchReq.Header.Set("X-Nostr-Auth", "Nostr "+base64.StdEncoding.EncodeToString(otherRaw))
	mismatchRec := httptest.NewRecorder()
	router.ServeHTTP(mismatchRec, mismatchReq)
	if mismatchRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on pubkey-mismatched L402 redemption, got %d", mismatchRec.Code)
	}

	// Rightful merchant pubkey (or macaroon-bound empty body) MUST still succeed because the token was not burned!
	validReq := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade", nil)
	validReq.Header.Set("Authorization", "L402 "+token)
	unsigned := httptest.NewRecorder()
	router.ServeHTTP(unsigned, validReq)
	if unsigned.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned replacement: %d", unsigned.Code)
	}
	proof := nostr.Event{Kind: 27235, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"method", "POST"}, {"u", "http://example.com/api/v1/subscriptions/upgrade"}}}
	if err := proof.Sign(merchSK); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(proof)
	validReq.Header.Set("X-Nostr-Auth", "Nostr "+base64.StdEncoding.EncodeToString(raw))
	wrongKey := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade?pubkey="+merchPK, nil)
	wrongKey.Header.Set("Authorization", "L402 "+token)
	attacker := nostr.Event{Kind: 27235, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"method", "POST"}, {"u", "http://example.com" + wrongKey.RequestURI}}}
	if err := attacker.Sign(otherSK); err != nil {
		t.Fatal(err)
	}
	badRaw, _ := json.Marshal(attacker)
	wrongKey.Header.Set("X-Nostr-Auth", "Nostr "+base64.StdEncoding.EncodeToString(badRaw))
	denied := httptest.NewRecorder()
	router.ServeHTTP(denied, wrongKey)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("wrong signing key: %d %s", denied.Code, denied.Body.String())
	}
	validRec := httptest.NewRecorder()
	router.ServeHTTP(validRec, validReq)
	if validRec.Code != http.StatusOK {
		t.Fatalf("expected rightful merchant to redeem unburned L402 token, got %d: %s", validRec.Code, validRec.Body.String())
	}

	// 4. Disabled promoted placements MUST return 403 BEFORE minting or burning a placement_boost L402 token
	boostBundle, err := l402Svc.MintChallenge(context.Background(), "l402", "placement_boost", 1000, merchPK, "", "")
	if err != nil {
		t.Fatalf("MintChallenge boost failed: %v", err)
	}
	boostToken := boostBundle.MacaroonB64 + ":" + ln.Preimage()
	boostReq := httptest.NewRequest(http.MethodPost, "/api/v1/placements/boost", bytes.NewReader([]byte(`{"coordinate":"30402:`+merchPK+`:mug"}`)))
	boostReq.Header.Set("Authorization", "L402 "+boostToken)
	boostRec := httptest.NewRecorder()
	router.ServeHTTP(boostRec, boostReq)
	if boostRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when promoted_slots disabled, got %d", boostRec.Code)
	}
	// Boost token must remain unconsumed!
	if _, _, err := l402Svc.VerifyAndConsumeL402TokenForActor(context.Background(), boostToken, "placement_boost", 1000, merchPK); err != nil {
		t.Fatalf("expected boost L402 token to remain unburned when promoted_slots is disabled, got %v", err)
	}

	// 5. /api/v1/payments/status/{paymentHash} returns 400 on malformed hex and 404 on unknown hash
	badHashRec := httptest.NewRecorder()
	router.ServeHTTP(badHashRec, httptest.NewRequest(http.MethodGet, "/api/v1/payments/status/not-a-hex-hash", nil))
	if badHashRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on malformed paymentHash, got %d", badHashRec.Code)
	}
	unknownHashRec := httptest.NewRecorder()
	router.ServeHTTP(unknownHashRec, httptest.NewRequest(http.MethodGet, "/api/v1/payments/status/ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", nil))
	if unknownHashRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown paymentHash, got %d", unknownHashRec.Code)
	}

	// 6. parseFloatOr rejects NaN / Inf and clamps [0, 1]
	if got := parseFloatOr("NaN", 0.05); got != 0.05 {
		t.Fatalf("expected NaN to fall back to 0.05, got %v", got)
	}
	if got := parseFloatOr("Inf", 0.05); got != 0.05 {
		t.Fatalf("expected Inf to fall back to 0.05, got %v", got)
	}
	if got := parseFloatOr("-2", 0.05); got != 0 {
		t.Fatalf("expected negative WoT to clamp to 0, got %v", got)
	}
}

func TestRelayTierQuotes(t *testing.T) {
	cfg := &config.Config{NIP98AuthEnabled: true, L402SecretKey: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
		L402InvoiceTTL: time.Minute, PaymentRateLimitPerMin: 120, HTTPRateLimitPerMin: 120,
		MonetizationRulesPath: "../../config/monetization_rules.json"}
	router := NewRouter(Dependencies{Cfg: cfg, Rules: rules.NewEngine(cfg), L402: payments.NewL402Service(cfg, nil, &stubRouterLightning{})})
	for tier, sats := range map[string]int{"craftsman": 4200, "artisan": 11111, "guildmaster": 21000, "patron": 42000, "journeyman": 0, "explorer": 0, "pioneer": 0, "pioneer_plus": 0, "renaissance": 0} {
		body, _ := json.Marshal(map[string]string{"tier": tier, "pubkey": nostr.Generate().Public().Hex()})
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade", bytes.NewReader(body)))
		want := http.StatusPaymentRequired
		if sats == 0 {
			want = http.StatusBadRequest
		}
		var quote struct {
			Amount int `json:"amount_sats"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &quote); err != nil || res.Code != want || quote.Amount != sats {
			t.Errorf("%s: HTTP %d, %s", tier, res.Code, res.Body.String())
		}
	}
}
