package reconcile

import (
	"context"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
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
	r := NewReconciler(&config.Config{}, nil)
	if err := SaveRawAndReconcile(ctx, nil, r, market, "wss://other.example"); err == nil {
		t.Fatal("market accepted without grant storage")
	}
}
