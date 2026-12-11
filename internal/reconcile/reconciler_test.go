package reconcile

import (
	"context"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

func TestIsTrustedAssertionSigner(t *testing.T) {
	trustedSK := nostr.Generate()
	trustedPK := nostr.GetPublicKey(trustedSK)
	untrustedSK := nostr.Generate()
	untrustedPK := nostr.GetPublicKey(untrustedSK)

	trustedEv := nostr.Event{PubKey: trustedPK, Kind: domain.KindNIP85UserAssert}
	untrustedEv := nostr.Event{PubKey: untrustedPK, Kind: domain.KindNIP85UserAssert}

	// Empty allowlist trusts all signers
	openRec := NewReconciler(&config.Config{}, nil)
	if !openRec.IsTrustedAssertionSigner(untrustedEv) {
		t.Fatalf("expected empty allowlist to trust any signer")
	}

	// Configured allowlist permits only listed signers
	strictRec := NewReconciler(&config.Config{BrainstormTrustedSigners: []string{trustedPK.Hex()}}, nil)
	if !strictRec.IsTrustedAssertionSigner(trustedEv) {
		t.Fatalf("expected configured trusted signer to pass")
	}
	if strictRec.IsTrustedAssertionSigner(untrustedEv) {
		t.Fatalf("expected unlisted signer to be rejected")
	}

	// SaveRawAndReconcile must reject untrusted kind:30382 upfront
	if err := SaveRawAndReconcile(context.Background(), nil, strictRec, untrustedEv, "wss://example.com"); err == nil {
		t.Fatalf("expected SaveRawAndReconcile to reject untrusted kind:30382 assertion")
	}
	if err := strictRec.ReconcileWoTAssertion(context.Background(), untrustedEv, "wss://example.com"); err == nil {
		t.Fatalf("expected ReconcileWoTAssertion to reject untrusted kind:30382 assertion")
	}
}

func TestEvaluatePolicy(t *testing.T) {
	r := NewReconciler(&config.Config{BlockedKeywords: []string{"contraband", "scam"}}, nil)

	status, reason := r.evaluatePolicy("Handcrafted Ceramic Mug", "Kiln-fired stoneware")
	if status != "allowed" || reason != nil {
		t.Fatalf("expected clean listing to be allowed, got status=%q reason=%v", status, reason)
	}

	status, reason = r.evaluatePolicy("Rare Item", "Definitely not a SCAM offer")
	if status != "blocked" || reason == nil {
		t.Fatalf("expected blocked keyword match, got status=%q reason=%v", status, reason)
	}
}

func TestHelpersAndNilSafety(t *testing.T) {
	var nilRec *Reconciler
	if nilRec.IsTombstoned(context.Background(), "pk", "id", "coord", 1) {
		t.Fatalf("nil reconciler must not report tombstoned")
	}
	if nilRec.IsEventTombstoned(context.Background(), nostr.Event{Kind: domain.KindProductListing}) {
		t.Fatalf("nil reconciler must not report event tombstoned")
	}
	if got := nonNilSlice(nil); got == nil || len(got) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", got)
	}
	if got := nullableStr("   "); got != nil {
		t.Fatalf("expected nil pointer for whitespace string, got %q", *got)
	}
	if got := nullableStr("hello"); got == nil || *got != "hello" {
		t.Fatalf("expected 'hello', got %v", got)
	}
	if got := marshalJSONStr(map[string]int{"a": 1}); got != `{"a":1}` {
		t.Fatalf("unexpected marshalJSONStr output: %s", got)
	}
	if got := marshalJSONStr(func() {}); got != "{}" {
		t.Fatalf("expected '{}' fallback for unmarshalable value, got %s", got)
	}
}
