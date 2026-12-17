package reconcile

import (
	"context"
	"errors"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/jackc/pgx/v5"
)

func TestIsTrustedAssertionSigner(t *testing.T) {
	trustedSK := nostr.Generate()
	trustedPK := nostr.GetPublicKey(trustedSK)
	untrustedSK := nostr.Generate()
	untrustedPK := nostr.GetPublicKey(untrustedSK)

	trustedEv := nostr.Event{PubKey: trustedPK, Kind: domain.KindNIP85UserAssert}
	untrustedEv := nostr.Event{PubKey: untrustedPK, Kind: domain.KindNIP85UserAssert}

	// Empty allowlist trusts all signers
	openRec := NewReconciler(&config.Config{}, nil, nil)
	if !openRec.IsTrustedAssertionSigner(untrustedEv) {
		t.Fatalf("expected empty allowlist to trust any signer")
	}

	// Configured allowlist permits only listed signers
	strictRec := NewReconciler(&config.Config{BrainstormTrustedSigners: []string{trustedPK.Hex()}}, nil, nil)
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
	r := NewReconciler(&config.Config{BlockedKeywords: []string{"contraband", "scam"}}, nil, nil)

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

func TestResolveListingShippableDestinations_CalculatedPolicyVsFlatRate(t *testing.T) {
	// 1. Country-limited calculated policy (projected US only) must NOT become worldwide
	usOnly, _, _ := resolveListingShippableDestinations([]resolvedShippingOptionRow{
		{service: "standard", countries: []string{"US"}, constraints: []byte(`{"pricing_mode":"calculated","destination_scope":"countries","conduit_shipping_policy":["2","{}"]}`)},
	})
	if len(usOnly) != 1 || usOnly[0] != "US" {
		t.Fatalf("expected US-only calculated policy to resolve to [US], got %v", usOnly)
	}

	// 2. Calculated policy with unresolved destinations must resolve to [__NONE__], NOT worldwide
	unresolved, _, _ := resolveListingShippableDestinations([]resolvedShippingOptionRow{
		{service: "standard", countries: nil, constraints: []byte(`{"pricing_mode":"calculated","destination_scope":"unresolved","conduit_shipping_policy":["2","{}"]}`)},
	})
	if len(unresolved) != 1 || unresolved[0] != "__NONE__" {
		t.Fatalf("expected unresolved calculated policy to resolve to [__NONE__], got %v", unresolved)
	}

	// 3. Explicitly worldwide calculated policy resolves to [*]
	worldwide, _, _ := resolveListingShippableDestinations([]resolvedShippingOptionRow{
		{service: "standard", countries: []string{"US"}, constraints: []byte(`{"pricing_mode":"calculated","destination_scope":"worldwide","conduit_shipping_policy":["2","{}"]}`)},
	})
	if len(worldwide) != 1 || worldwide[0] != "*" {
		t.Fatalf("expected explicit worldwide policy to resolve to [*], got %v", worldwide)
	}

	// 4. Countryless flat-rate option (no policy) preserves existing worldwide [*] behavior
	flatWorldwide, _, _ := resolveListingShippableDestinations([]resolvedShippingOptionRow{
		{service: "standard", countries: nil, constraints: []byte(`{}`)},
	})
	if len(flatWorldwide) != 1 || flatWorldwide[0] != "*" {
		t.Fatalf("expected countryless flat-rate shipping option to preserve [*], got %v", flatWorldwide)
	}

	// 5. Region-only calculated policy (regions: ["US-TX"], countries: nil) projects [US] instead of [__NONE__]
	regionOnly, regionsOut, _ := resolveListingShippableDestinations([]resolvedShippingOptionRow{
		{service: "standard", countries: nil, regions: []string{"US-TX"}, constraints: []byte(`{"pricing_mode":"calculated","destination_scope":"countries","conduit_shipping_policy":["2","{}"]}`)},
	})
	if len(regionOnly) != 1 || regionOnly[0] != "US" || len(regionsOut) != 1 || regionsOut[0] != "US-TX" {
		t.Fatalf("expected region-only calculated policy to resolve countries=[US] regions=[US-TX], got countries=%v regions=%v", regionOnly, regionsOut)
	}

	// 6. International-only fallback (disabled US domestic) resolves to [*, !US] when no option covers US
	intlOnly, _, _ := resolveListingShippableDestinations([]resolvedShippingOptionRow{
		{service: "standard", countries: []string{"CA"}, constraints: []byte(`{"pricing_mode":"calculated","destination_scope":"international_only","origin_country":"US","conduit_shipping_policy":["2","{}"]}`)},
	})
	if len(intlOnly) != 2 || intlOnly[0] != "*" || intlOnly[1] != "!US" {
		t.Fatalf("expected international_only policy with disabled US domestic to resolve to [*, !US], got %v", intlOnly)
	}

	// 7. International-only fallback + separate US domestic delivery option combines to full worldwide [*]
	intlPlusDomestic, _, _ := resolveListingShippableDestinations([]resolvedShippingOptionRow{
		{service: "standard", countries: []string{"CA"}, constraints: []byte(`{"pricing_mode":"calculated","destination_scope":"international_only","origin_country":"US","conduit_shipping_policy":["2","{}"]}`)},
		{service: "express", countries: []string{"US"}, constraints: []byte(`{"pricing_mode":"calculated","destination_scope":"countries","conduit_shipping_policy":["2","{}"]}`)},
	})
	if len(intlPlusDomestic) != 1 || intlPlusDomestic[0] != "*" {
		t.Fatalf("expected international_only + US domestic option to combine to [*], got %v", intlPlusDomestic)
	}

	// 8. International-only fallback paired with explicit US local pickup retains US in both publish orders
	intlRow := resolvedShippingOptionRow{
		service:     "standard",
		countries:   []string{"CA"},
		constraints: []byte(`{"pricing_mode":"calculated","destination_scope":"international_only","origin_country":"US","conduit_shipping_policy":["2","{}"]}`),
	}
	usPickupRow := resolvedShippingOptionRow{
		service:   "pickup",
		countries: []string{"US"},
	}
	order1, _, pickup1 := resolveListingShippableDestinations([]resolvedShippingOptionRow{intlRow, usPickupRow})
	order2, _, pickup2 := resolveListingShippableDestinations([]resolvedShippingOptionRow{usPickupRow, intlRow})
	if !pickup1 || len(order1) != 1 || order1[0] != "*" {
		t.Fatalf("expected [intl_only(US), pickup(US)] to retain US and resolve to [*], got %v (pickup=%v)", order1, pickup1)
	}
	if !pickup2 || len(order2) != 1 || order2[0] != "*" {
		t.Fatalf("expected [pickup(US), intl_only(US)] to retain US and resolve to [*], got %v (pickup=%v)", order2, pickup2)
	}

	// 9. Unresolved shipping policy without location or pickup must NOT satisfy hasUsableFulfillmentCoverage
	if hasUsableFulfillmentCoverage("", unresolved, false) {
		t.Fatalf("unresolved calculated shipping policy [__NONE__] must NOT count as valid fulfillment")
	}
	if !hasUsableFulfillmentCoverage("Austin, TX", unresolved, false) {
		t.Fatalf("explicit listing pickup location must count as valid fulfillment")
	}
	if !hasUsableFulfillmentCoverage("", nil, true) {
		t.Fatalf("pickup shipping option must count as valid fulfillment")
	}
	if !hasUsableFulfillmentCoverage("", usOnly, false) || !hasUsableFulfillmentCoverage("", intlOnly, false) {
		t.Fatalf("resolved country or international_only shipping must count as valid fulfillment")
	}
}

type fakeWinnerRow struct {
	id  string
	err error
}

func (r fakeWinnerRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) > 0 {
		if s, ok := dest[0].(*string); ok {
			*s = r.id
		}
	}
	return nil
}

type fakeWinnerQuerier struct {
	row pgx.Row
}

func (q fakeWinnerQuerier) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	return q.row
}

func TestIsCurrentStoredWinner_PropagatesLookupErrorsVsNoRows(t *testing.T) {
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	ev := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", pk.Hex()}, {"rank", "90"}},
	}
	_ = ev.Sign(sk)

	// 1. Deadline/query error during winner lookup must be propagated (never conflated with non-winner)
	if match, err := isCurrentStoredWinner(context.Background(), fakeWinnerQuerier{row: fakeWinnerRow{err: context.DeadlineExceeded}}, ev, pk.Hex()); !errors.Is(err, context.DeadlineExceeded) || match {
		t.Fatalf("expected context.DeadlineExceeded to propagate, got match=%v err=%v", match, err)
	}
	// 2. Genuine pgx.ErrNoRows returns (false, nil)
	if match, err := isCurrentStoredWinner(context.Background(), fakeWinnerQuerier{row: fakeWinnerRow{err: pgx.ErrNoRows}}, ev, pk.Hex()); err != nil || match {
		t.Fatalf("expected pgx.ErrNoRows to return (false, nil), got match=%v err=%v", match, err)
	}
	// 3. Matching stored ID returns (true, nil)
	if match, err := isCurrentStoredWinner(context.Background(), fakeWinnerQuerier{row: fakeWinnerRow{id: ev.ID.Hex()}}, ev, pk.Hex()); err != nil || !match {
		t.Fatalf("expected matching stored ID to return (true, nil), got match=%v err=%v", match, err)
	}
	// 4. Different stored ID returns (false, nil)
	if match, err := isCurrentStoredWinner(context.Background(), fakeWinnerQuerier{row: fakeWinnerRow{id: "00"}}, ev, pk.Hex()); err != nil || match {
		t.Fatalf("expected different stored ID to return (false, nil), got match=%v err=%v", match, err)
	}
}
