package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

func TestVerifyNIP98Request_ReplayPayloadAndToggles(t *testing.T) {
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)

	// 1. Single-use anti-replay enforcement
	verifier := NewNIP98Verifier(&config.Config{
		NIP98AuthEnabled:    true,
		NIP98ProtectAllREST: true,
		NIP98MaxSkew:        60 * time.Second,
	})

	ev := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP98HTTPAuth,
		Tags: nostr.Tags{
			{"u", "https://relay.conduit.market/api/v1/merchant/me/telemetry"},
			{"method", "GET"},
		},
	}
	_ = ev.Sign(sk)
	raw, _ := json.Marshal(ev)
	b64 := base64.StdEncoding.EncodeToString(raw)

	req1 := httptest.NewRequest(http.MethodGet, "https://relay.conduit.market/api/v1/merchant/me/telemetry", nil)
	req1.Header.Set("Authorization", "Nostr "+b64)
	gotPK, err := verifier.VerifyRequest(req1)
	if err != nil || gotPK != pk.Hex() {
		t.Fatalf("expected first NIP-98 verification to pass, got pk=%s err=%v", gotPK, err)
	}

	reqReplay := httptest.NewRequest(http.MethodGet, "https://relay.conduit.market/api/v1/merchant/me/telemetry", nil)
	reqReplay.Header.Set("Authorization", "Nostr "+b64)
	if _, err := verifier.VerifyRequest(reqReplay); err == nil {
		t.Fatalf("expected replayed NIP-98 token to be rejected")
	}

	// 2. Payload SHA-256 tamper detection + X-Nostr-Auth co-existence alongside Authorization: L402
	bodyGood := []byte(`{"pubkey":"` + pk.Hex() + `"}`)
	sum := sha256.Sum256(bodyGood)
	postEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP98HTTPAuth,
		Tags: nostr.Tags{
			{"u", "https://relay.conduit.market/api/v1/subscriptions/upgrade"},
			{"method", "POST"},
			{"payload", hex.EncodeToString(sum[:])},
		},
	}
	_ = postEv.Sign(sk)
	postRaw, _ := json.Marshal(postEv)
	postB64 := base64.StdEncoding.EncodeToString(postRaw)

	tamperedReq := httptest.NewRequest(http.MethodPost, "https://relay.conduit.market/api/v1/subscriptions/upgrade", bytes.NewReader([]byte(`{"pubkey":"tampered"}`)))
	tamperedReq.Header.Set("Authorization", "L402 mac:preimage")
	tamperedReq.Header.Set("X-Nostr-Auth", "Nostr "+postB64)
	if _, err := verifier.VerifyRequest(tamperedReq); err == nil {
		t.Fatalf("expected tampered POST body to fail NIP-98 payload sha256 check")
	}

	validPostReq := httptest.NewRequest(http.MethodPost, "https://relay.conduit.market/api/v1/subscriptions/upgrade", bytes.NewReader(bodyGood))
	validPostReq.Header.Set("Authorization", "L402 mac:preimage")
	validPostReq.Header.Set("X-Nostr-Auth", "Nostr "+postB64)
	if got, err := verifier.VerifyRequest(validPostReq); err != nil || got != pk.Hex() {
		t.Fatalf("expected valid X-Nostr-Auth + payload hash to pass, got %v", err)
	}

	// 2b. Omitting `payload` tag when a non-empty POST body is present MUST be rejected
	noPayloadEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP98HTTPAuth,
		Tags: nostr.Tags{
			{"u", "https://relay.conduit.market/api/v1/subscriptions/upgrade"},
			{"method", "POST"},
		},
	}
	_ = noPayloadEv.Sign(sk)
	noPayloadRaw, _ := json.Marshal(noPayloadEv)
	noPayloadReq := httptest.NewRequest(http.MethodPost, "https://relay.conduit.market/api/v1/subscriptions/upgrade", bytes.NewReader(bodyGood))
	noPayloadReq.Header.Set("X-Nostr-Auth", "Nostr "+base64.StdEncoding.EncodeToString(noPayloadRaw))
	if _, err := verifier.VerifyRequest(noPayloadReq); err == nil {
		t.Fatalf("SECURITY FAILURE: NIP-98 accepted non-empty POST body without a payload sha256 tag")
	}

	// 3. .env toggle NIP98_AUTH_ENABLED=false disables NIP-98 enforcement cleanly
	disabledVerifier := NewNIP98Verifier(&config.Config{NIP98AuthEnabled: false})
	handler := disabledVerifier.RequireMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := GetNIP98Pubkey(r.Context())
		if !ok || p != pk.Hex() {
			t.Fatalf("expected X-Dev-Pubkey fallback when NIP98_AUTH_ENABLED=false")
		}
		w.WriteHeader(http.StatusOK)
	}))
	devReq := httptest.NewRequest(http.MethodGet, "/api/v1/merchant/me/telemetry", nil)
	devReq.Header.Set("X-Dev-Pubkey", pk.Hex())
	devRec := httptest.NewRecorder()
	handler.ServeHTTP(devRec, devReq)
	if devRec.Code != http.StatusOK {
		t.Fatalf("expected 200 when NIP98_AUTH_ENABLED=false, got %d", devRec.Code)
	}

	// 4. AppGateMiddleware MUST NOT allow fake Authorization: L402 header to bypass app-key on free feed routes
	gate := AppGateMiddleware(&config.Config{
		AllowedAppOrigins: []string{"https://shop.conduit.market"},
		ConduitAppAPIKeys: map[string]struct{}{"real_app_secret_key": {}},
	})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	bypassAttempt := httptest.NewRequest(http.MethodGet, "/api/v1/feeds/search?q=coffee", nil)
	bypassAttempt.Header.Set("Authorization", "L402 forged:garbage")
	bypassRec := httptest.NewRecorder()
	gate.ServeHTTP(bypassRec, bypassAttempt)
	if bypassRec.Code != http.StatusForbidden {
		t.Fatalf("SECURITY FAILURE: fake L402 header bypassed X-Conduit-App-Key on /api/v1/feeds/search (got %d)", bypassRec.Code)
	}

	// 5. AppGateMiddleware MUST strip any upstream wildcard CORS header when ALLOWED_APP_ORIGINS is restricted
	corsReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	corsReq.Header.Set("Origin", "https://evil.example")
	corsRec := httptest.NewRecorder()
	corsRec.Header().Set("Access-Control-Allow-Origin", "*")
	gate.ServeHTTP(corsRec, corsReq)
	if got := corsRec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("SECURITY FAILURE: disallowed Origin leaked Access-Control-Allow-Origin=%q", got)
	}
}
