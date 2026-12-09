package auth

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/conduit-market/newrelay/internal/domain"
)

func TestVerifyNIP98Request(t *testing.T) {
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)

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

	req := httptest.NewRequest(http.MethodGet, "https://relay.conduit.market/api/v1/merchant/me/telemetry", nil)
	req.Header.Set("Authorization", "Nostr "+b64)

	gotPK, err := VerifyNIP98Request(req, 60*time.Second)
	if err != nil {
		t.Fatalf("VerifyNIP98Request failed: %v", err)
	}
	if gotPK != pk.Hex() {
		t.Fatalf("expected %s, got %s", pk.Hex(), gotPK)
	}
}
