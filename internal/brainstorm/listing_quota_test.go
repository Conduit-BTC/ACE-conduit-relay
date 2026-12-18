package brainstorm

import (
	"context"
	"iter"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/reconcile"
)

func TestRejectedListingExcludedFromLiveSearch(t *testing.T) {
	sk := nostr.Generate()
	denied := nostr.Event{Kind: domain.KindProductListing, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", "denied"}}}
	allowed := nostr.Event{Kind: domain.KindProductListing, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", "allowed"}}}
	for _, ev := range []*nostr.Event{&denied, &allowed} {
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
	}
	upstream := khatru.NewRelay()
	upstream.QueryStored = func(_ context.Context, _ nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			if yield(denied) {
				yield(allowed)
			}
		}
	}
	ts := httptest.NewServer(upstream)
	defer ts.Close()
	svc := NewService(&config.Config{
		BrainstormSearchRelays: []string{"ws" + strings.TrimPrefix(ts.URL, "http")},
		BrainstormTimeout:      2 * time.Second,
	}, nil, nil)
	svc.persistFn = func(_ context.Context, ev nostr.Event, _ string) error {
		if ev.ID == denied.ID {
			return reconcile.ErrListingCap
		}
		return nil
	}
	result, err := svc.Search(context.Background(), SearchRequest{Scope: "products", Query: "shirt"})
	if err != nil || len(result.RawEvents) != 1 || result.RawEvents[0].ID != allowed.ID || len(result.EventIDs) != 1 || result.EventIDs[0] != allowed.ID.Hex() {
		t.Fatalf("expected only the accepted listing: %+v %v", result, err)
	}
}
