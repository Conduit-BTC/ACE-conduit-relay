package payments

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
)

type mockLightning struct {
	mu           sync.Mutex
	lastPreimage string
	lastHash     string
}

func newMockLightning() *mockLightning {
	return &mockLightning{}
}

func (m *mockLightning) ProviderName() string { return "lnbits" }

func (m *mockLightning) CreateInvoice(_ context.Context, _ int64, _ string, expirySec int) (*InvoiceResult, error) {
	pre := make([]byte, 32)
	_, _ = rand.Read(pre)
	sum := sha256.Sum256(pre)
	m.mu.Lock()
	m.lastPreimage = hex.EncodeToString(pre)
	m.lastHash = hex.EncodeToString(sum[:])
	hash := m.lastHash
	m.mu.Unlock()
	return &InvoiceResult{
		Bolt11:      "lnbc210u1ptestinvoice",
		PaymentHash: hash,
		ExpiresAt:   time.Now().Unix() + int64(expirySec),
	}, nil
}

func (m *mockLightning) Preimage() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastPreimage
}

func (m *mockLightning) LookupInvoice(_ context.Context, paymentHash string) (*InvoiceStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &InvoiceStatus{
		Settled:     paymentHash == m.lastHash,
		Preimage:    m.lastPreimage,
		AmountSats:  11111,
		PaymentHash: paymentHash,
	}, nil
}

func TestL402HardenedSecurityLifecycle(t *testing.T) {
	// 1. Weak or placeholder L402_SECRET_KEY MUST be rejected
	weakSvc := NewL402Service(&config.Config{L402SecretKey: placeholderL402Secret}, nil, newMockLightning())
	if _, err := weakSvc.MintChallenge(context.Background(), "l402", "subscription_artisan", 11111, "", "", ""); err == nil {
		t.Fatalf("expected placeholder L402_SECRET_KEY to be rejected")
	}

	cfg := &config.Config{
		L402SecretKey:          "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		L402InvoiceTTL:         15 * time.Minute,
		PaymentRateLimitPerMin: 20,
	}
	mockLN := newMockLightning()
	svc := NewL402Service(cfg, nil, mockLN)

	merchPK := nostr.GetPublicKey(nostr.Generate()).Hex()
	protected := svc.RequirePayment(11111, "subscription_artisan")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bound, ok := GetBoundPayerPubkey(r.Context())
		if !ok || bound != merchPK {
			t.Fatalf("expected bound payer pubkey %s, got %s", merchPK, bound)
		}
		w.WriteHeader(http.StatusOK)
	}))

	// 2. Unpaid request receives HTTP 402 + WWW-Authenticate L402 challenge bound to merchPK
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade?pubkey="+merchPK, nil)
	rec1 := httptest.NewRecorder()
	protected.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusPaymentRequired || rec1.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("expected 402 Payment Required + WWW-Authenticate, got %d", rec1.Code)
	}

	// 3. Mint challenge & verify valid L402 <macaroon>:<preimage> succeeds ONCE and blocks replay
	bundle, err := svc.MintChallenge(context.Background(), "l402", "subscription_artisan", 11111, merchPK, "", "")
	if err != nil {
		t.Fatalf("MintChallenge failed: %v", err)
	}
	token := bundle.MacaroonB64 + ":" + mockLN.Preimage()

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade", nil)
	req2.Header.Set("Authorization", "L402 "+token)
	rec2 := httptest.NewRecorder()
	protected.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK with valid L402 preimage, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// Replay of exact same L402 token MUST be rejected with 401
	reqReplay := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade", nil)
	reqReplay.Header.Set("Authorization", "L402 "+token)
	recReplay := httptest.NewRecorder()
	protected.ServeHTTP(recReplay, reqReplay)
	if recReplay.Code != http.StatusUnauthorized {
		t.Fatalf("SECURITY FAILURE: replayed L402 token was not rejected (got %d)", recReplay.Code)
	}

	// 4. Cross-capability & insufficient-amount downgrade attacks MUST fail
	cheapBundle, _ := svc.MintChallenge(context.Background(), "l402", "wot_export", 10, "", "", "")
	cheapToken := cheapBundle.MacaroonB64 + ":" + mockLN.Preimage()
	if _, _, err := svc.VerifyAndConsumeL402Token(context.Background(), cheapToken, "subscription_artisan", 11111); err == nil {
		t.Fatalf("expected 10-sat wot_export token to be rejected on 11111-sat subscription_artisan")
	}

	// 5. Path traversal / non-hex payment_hash MUST be rejected before outbound LNBits HTTP call
	lnbits := &LNBitsProvider{BaseURL: "https://lnbits.example.com", InvoiceAPIKey: "secret"}
	if _, err := lnbits.LookupInvoice(context.Background(), "../../api/v1/wallet"); err == nil {
		t.Fatalf("expected path-traversal payment_hash to be rejected")
	}

	// 6. VerifyAndConsumeL402TokenForActor MUST NOT burn a valid paid token when requiredPubkey mismatches macaroon pubkey
	actorBundle, err := svc.MintChallenge(context.Background(), "l402", "subscription_artisan", 11111, merchPK, "", "")
	if err != nil {
		t.Fatalf("MintChallenge failed: %v", err)
	}
	actorToken := actorBundle.MacaroonB64 + ":" + mockLN.Preimage()
	otherPK := nostr.GetPublicKey(nostr.Generate()).Hex()
	if gotPeek := PeekMacaroonPubkey(actorToken); gotPeek != merchPK {
		t.Fatalf("expected PeekMacaroonPubkey=%s, got %s", merchPK, gotPeek)
	}
	if _, _, err := svc.VerifyAndConsumeL402TokenForActor(context.Background(), actorToken, "subscription_artisan", 11111, otherPK); err == nil {
		t.Fatalf("expected pubkey mismatch to fail")
	}
	// Token must STILL be redeemable by the rightful bound pubkey!
	if _, _, err := svc.VerifyAndConsumeL402TokenForActor(context.Background(), actorToken, "subscription_artisan", 11111, merchPK); err != nil {
		t.Fatalf("expected unburned token to remain redeemable by rightful pubkey, got %v", err)
	}
}

func TestParseNWCURI(t *testing.T) {
	walletSK := nostr.Generate()
	walletPK := nostr.GetPublicKey(walletSK)
	clientSK := nostr.Generate()

	uri := "nostr+walletconnect://" + walletPK.Hex() + "?relay=wss%3A%2F%2Frelay.getalby.com%2Fv1&secret=" + clientSK.Hex()
	p, err := NewNWCProvider(uri)
	if err != nil {
		t.Fatalf("NewNWCProvider failed: %v", err)
	}
	if p.WalletPubkey != walletPK || len(p.Relays) != 1 {
		t.Fatalf("unexpected NWC provider fields: %+v", p)
	}
}
