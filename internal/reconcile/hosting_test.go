package reconcile

import (
	"context"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

func TestMarketAdmissionFailsClosed(t *testing.T) {
	ctx := context.Background()
	market := nostr.Event{Kind: domain.KindEventMarket}
	if err := SaveRawAndReconcile(ctx, nil, nil, market, "conduit"); err == nil {
		t.Fatal("market accepted without a policy")
	}
	for _, kind := range []nostr.Kind{domain.KindMerchantBooth, domain.KindCalendarDate, domain.KindCalendarTime, domain.KindCalendarSeries, domain.KindDeletion} {
		if err := SaveRawAndReconcile(ctx, nil, nil, nostr.Event{Kind: kind}, "conduit"); err != nil {
			t.Fatalf("hosting check applied to %d: %v", kind, err)
		}
	}
	engine := rules.NewEngine(&config.Config{})
	r := NewReconciler(&config.Config{}, nil, engine)
	for _, pol := range []string{`{}`, `{"enabled":false,"access_mode":"subscriber_only","allowed_tiers":["artisan"]}`, `{"enabled":true,"access_mode":"public","allowed_tiers":["artisan"]}`, `{"enabled":true,"access_mode":"subscriber_only"}`} {
		if err := engine.LoadFromJSON([]byte(`{"capabilities":{"event:host":`+pol+`}}`), "test"); err != nil {
			t.Fatal(err)
		}
		if err := SaveRawAndReconcile(ctx, nil, r, market, "wss://other.example"); !IsPermanentRejection(err) {
			t.Fatalf("policy %s did not reject market: %v", pol, err)
		}
	}
}
