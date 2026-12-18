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
)

func TestObserverResolution(t *testing.T) {
	root, key := strings.Repeat("1", 64), strings.Repeat("a", 64)
	q := SearchRequest{Query: "tea observer:" + strings.ToUpper(key)}
	if err := q.resolveObserver(root, ""); err != nil || q.ObserverPubkey != key || q.Query != "tea" {
		t.Fatalf("observer normalization: %+v %v", q, err)
	}
	if HashSearchQuery(q) == HashSearchQuery(SearchRequest{Query: "tea", ObserverPubkey: root}) {
		t.Fatal("personal cache key matches root")
	}
	for _, query := range []string{"observer:" + root, "include:spam", "observer:bogus"} {
		req := SearchRequest{Query: query, ObserverPubkey: key}
		if req.resolveObserver(root, "") != ErrInvalidObserver {
			t.Errorf("accepted conflicting query %s", query)
		}
	}
}

func TestPersonalObserverFallback(t *testing.T) {
	root, key := strings.Repeat("1", 64), strings.Repeat("2", 64)
	s := NewService(&config.Config{ConduitRootObserverPubkey: root}, nil, nil)
	req := SearchRequest{ObserverPubkey: key, Query: "tea"}
	res, err := s.searchResolved(context.Background(), req)
	if err != nil || !res.ObserverFallback || res.RequestedObserverPubkey != key || res.ObserverPubkey != root || res.Source != "postgres_local_fallback" {
		t.Fatalf("fallback: %+v %v", res, err)
	}
	req.Scope = "ws_nip50"
	if _, err := s.searchResolved(context.Background(), req); err == nil {
		t.Fatal("websocket silently changed perspective")
	}
}

func TestPersonalObserverLiveAndEmpty(t *testing.T) {
	root, key := strings.Repeat("1", 64), strings.Repeat("2", 64)
	ev := nostr.Event{Kind: 0, CreatedAt: nostr.Now(), Content: `{"name":"tea"}`}
	if err := ev.Sign(nostr.Generate()); err != nil {
		t.Fatal(err)
	}
	relay := khatru.NewRelay()
	relay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			if !strings.Contains(filter.Search, "observer:"+key) {
				t.Errorf("unexpected observer: %s", filter.Search)
			}
			if strings.HasPrefix(filter.Search, "tea ") {
				yield(ev)
			}
		}
	}
	ts := httptest.NewServer(relay)
	defer ts.Close()
	s := NewService(&config.Config{ConduitRootObserverPubkey: root, BrainstormSearchRelays: []string{"ws" + strings.TrimPrefix(ts.URL, "http")}, BrainstormTimeout: 2 * time.Second}, nil, nil)
	for query, source := range map[string]string{"tea": "brainstorm_live", "coffee": "brainstorm_empty"} {
		res, err := s.searchResolved(context.Background(), SearchRequest{Query: query, ObserverPubkey: key})
		if err != nil || res.ObserverFallback || res.ObserverPubkey != key || res.Source != source {
			t.Fatalf("%s: %+v %v", query, res, err)
		}
	}
}
