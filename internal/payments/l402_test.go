package payments

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/conduit-market/newrelay/internal/config"
)

type mockLightning struct {
	preimageHex string
	hashHex     string
}

func newMockLightning() *mockLightning {
	pre := make([]byte, 32)
	for i := range pre {
		pre[i] = byte(i + 1)
	}
	sum := sha256.Sum256(pre)
	return &mockLightning{
		preimageHex: hex.EncodeToString(pre),
		hashHex:     hex.EncodeToString(sum[:]),
	}
}

func (m *mockLightning) ProviderName() string { return "lnbits" }

func (m *mockLightning) CreateInvoice(_ context.Context, _ int64, _ string, expirySec int) (*InvoiceResult, error) {
	return &InvoiceResult{
		Bolt11:      "lnbc210u1ptestinvoice",
		PaymentHash: m.hashHex,
		ExpiresAt:   time.Now().Unix() + int64(expirySec),
	}, nil
}

func (m *mockLightning) LookupInvoice(_ context.Context, paymentHash string) (*InvoiceStatus, error) {
	return &InvoiceStatus{
		Settled:     paymentHash == m.hashHex,
		Preimage:    m.preimageHex,
		AmountSats:  21000,
		PaymentHash: paymentHash,
	}, nil
}

func TestL402ChallengeAndVerificationLifecycle(t *testing.T) {
	cfg := &config.Config{
		L402SecretKey:  "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		L402InvoiceTTL: 15 * time.Minute,
	}
	mockLN := newMockLightning()
	svc := NewL402Service(cfg, nil, mockLN)

	protected := svc.RequirePayment(21000, "subscription_pro")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hash, ok := GetSettledPaymentHash(r.Context())
		if !ok || hash != mockLN.hashHex {
			t.Fatalf("expected settled payment hash in context")
		}
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Unpaid request receives HTTP 402 + WWW-Authenticate L402 challenge
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade", nil)
	rec1 := httptest.NewRecorder()
	protected.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 Payment Required, got %d", rec1.Code)
	}
	if rec1.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("expected WWW-Authenticate header")
	}

	// 2. Mint challenge and verify valid L402 <macaroon>:<preimage> succeeds
	bundle, err := svc.MintChallenge(context.Background(), "l402", "subscription_pro", 21000, "", "", "")
	if err != nil {
		t.Fatalf("MintChallenge failed: %v", err)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/subscriptions/upgrade", nil)
	req2.Header.Set("Authorization", "L402 "+bundle.MacaroonB64+":"+mockLN.preimageHex)
	rec2 := httptest.NewRecorder()
	protected.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK with valid L402 preimage, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// 3. Capability caveat mismatch must fail
	if _, err := svc.VerifyL402Token(context.Background(), bundle.MacaroonB64+":"+mockLN.preimageHex, "wot_export"); err == nil {
		t.Fatalf("expected capability caveat mismatch to be rejected")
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
