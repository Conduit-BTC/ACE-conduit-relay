package brainstorm

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

func makeNIP85Assert(t *testing.T, sk nostr.SecretKey, ts nostr.Timestamp) nostr.Event {
	t.Helper()
	ev := nostr.Event{
		PubKey:    nostr.GetPublicKey(sk),
		CreatedAt: ts,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "50"}},
	}
	if err := ev.Sign(sk); err != nil {
		t.Fatalf("sign: %v", err)
	}
	return ev
}

// startNIP85Relay serves events newest-first honoring Since/Until/Limit, returning at most respCap events
// per REQ regardless of the requested Limit (respCap <= 0 disables the cap).
func startNIP85Relay(t *testing.T, events []nostr.Event, respCap int) string {
	t.Helper()
	return startMutableNIP85Relay(t, func() []nostr.Event { return events }, respCap)
}

func startMutableNIP85Relay(t *testing.T, snapshot func() []nostr.Event, respCap int) string {
	t.Helper()
	rl := khatru.NewRelay()
	rl.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			var matched []nostr.Event
			for _, ev := range snapshot() {
				if filter.Matches(ev) {
					matched = append(matched, ev)
				}
			}
			sort.Slice(matched, func(i, j int) bool {
				if matched[i].CreatedAt != matched[j].CreatedAt {
					return matched[i].CreatedAt > matched[j].CreatedAt
				}
				return matched[i].ID.Hex() < matched[j].ID.Hex()
			})
			limit := filter.Limit
			if respCap > 0 && (limit <= 0 || limit > respCap) {
				limit = respCap
			}
			for i, ev := range matched {
				if limit > 0 && i >= limit {
					return
				}
				if !yield(ev) {
					return
				}
			}
		}
	}
	ts := httptest.NewServer(rl)
	t.Cleanup(ts.Close)
	return "ws" + strings.TrimPrefix(ts.URL, "http")
}

func TestSyncNIP85Relay_UpstreamCapBelowRequestedLimitDoesNotSkipAssertions(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	now := nostr.Now()

	tieA := makeNIP85Assert(t, signerSK, now-6)
	tieB := makeNIP85Assert(t, signerSK, now-6)
	events := []nostr.Event{
		makeNIP85Assert(t, signerSK, now-2),
		makeNIP85Assert(t, signerSK, now-4),
		tieA, tieB,
		makeNIP85Assert(t, signerSK, now-200),
		makeNIP85Assert(t, signerSK, now-300),
		makeNIP85Assert(t, signerSK, now-400),
	}
	wsURL := startNIP85Relay(t, events, 3)

	svc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	var mu sync.Mutex
	persisted := map[nostr.ID]bool{}
	svc.persistFn = func(_ context.Context, ev nostr.Event, _ string) error {
		mu.Lock()
		persisted[ev.ID] = true
		mu.Unlock()
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.syncNIP85Relay(ctx, wsURL, []nostr.PubKey{signerPK}, true); err != nil {
		t.Fatalf("syncNIP85Relay failed: %v", err)
	}
	for _, ev := range events {
		if !persisted[ev.ID] {
			t.Fatalf("assertion at %d skipped by capped relay sync", ev.CreatedAt)
		}
	}
	svc.mu.RLock()
	cur := svc.nip85Cursors[wsURL]
	cp := svc.nip85Backfills[wsURL]
	svc.mu.RUnlock()
	if cp != nil || cur != int64(now-2) {
		t.Fatalf("expected completed window with cursor %d, got cursor=%d checkpoint=%v", int64(now-2), cur, cp)
	}
}

func TestSyncNIP85Relay_CappedExactSecondKeepsCursor(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	now := nostr.Now()
	tiedTS := now - 50

	var mu sync.Mutex
	events := []nostr.Event{makeNIP85Assert(t, signerSK, now-5), makeNIP85Assert(t, signerSK, now-500)}
	for i := 0; i < 5; i++ {
		events = append(events, makeNIP85Assert(t, signerSK, tiedTS))
	}
	wsURL := startMutableNIP85Relay(t, func() []nostr.Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]nostr.Event(nil), events...)
	}, 3)

	svc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	svc.persistFn = func(context.Context, nostr.Event, string) error { return nil }

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for pass := 1; pass <= 3; pass++ {
		err := svc.syncNIP85Relay(ctx, wsURL, []nostr.PubKey{signerPK}, true)
		if !errors.Is(err, errNIP85CappedWindow) {
			t.Fatalf("pass %d: expected errNIP85CappedWindow for undrainable capped second, got %v", pass, err)
		}
		svc.mu.RLock()
		cur := svc.nip85Cursors[wsURL]
		svc.mu.RUnlock()
		if cur != 0 {
			t.Fatalf("pass %d: cursor must not advance past an undrained capped second, got %d", pass, cur)
		}
	}

	// The signer replaces most assertions at the blocked second; the next pass must rescan it and finish.
	mu.Lock()
	events = events[:4]
	mu.Unlock()
	if err := svc.syncNIP85Relay(ctx, wsURL, []nostr.PubKey{signerPK}, true); err != nil {
		t.Fatalf("expected blocked second to drain once it fits under the cap, got %v", err)
	}
	svc.mu.RLock()
	cur := svc.nip85Cursors[wsURL]
	cp := svc.nip85Backfills[wsURL]
	svc.mu.RUnlock()
	if cp != nil || cur != int64(now-5) {
		t.Fatalf("expected completed window with cursor %d, got cursor=%d checkpoint=%v", int64(now-5), cur, cp)
	}
}

func TestSyncNIP85Relay_WriteBudgetBoundsBatchAndResumesFromPersistedPage(t *testing.T) {
	for _, pageLimit := range []int{2, 400} {
		t.Run(fmt.Sprintf("page_limit_%d", pageLimit), func(t *testing.T) {
			testNIP85WriteBudgetResume(t, pageLimit)
		})
	}
}

func testNIP85WriteBudgetResume(t *testing.T, pageLimit int) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	now := nostr.Now()

	var events []nostr.Event
	for i := 0; i < 8; i++ {
		events = append(events, makeNIP85Assert(t, signerSK, now-nostr.Timestamp(10+i*10)))
	}
	wsURL := startNIP85Relay(t, events, 0)

	svc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	svc.nip85PageLimit = pageLimit
	svc.nip85WriteBudget = 150 * time.Millisecond
	svc.nip85HeadBudget = 50 * time.Millisecond
	var mu sync.Mutex
	persisted := map[nostr.ID]bool{}
	svc.persistFn = func(pCtx context.Context, ev nostr.Event, _ string) error {
		select {
		case <-time.After(60 * time.Millisecond):
		case <-pCtx.Done():
			return pCtx.Err()
		}
		mu.Lock()
		persisted[ev.ID] = true
		mu.Unlock()
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	start := time.Now()
	if err := svc.syncNIP85Relay(ctx, wsURL, []nostr.PubKey{signerPK}, true); err != nil {
		t.Fatalf("pass 1: write budget exhaustion with page progress should checkpoint, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("pass 1 writes were not bounded by the aggregate write budget (took %v)", elapsed)
	}
	svc.mu.RLock()
	cur := svc.nip85Cursors[wsURL]
	cp := svc.nip85Backfills[wsURL]
	svc.mu.RUnlock()
	if cur != 0 || cp == nil {
		t.Fatalf("pass 1 must checkpoint without committing the cursor, got cursor=%d checkpoint=%v", cur, cp)
	}

	for pass := 2; pass <= 30; pass++ {
		if err := svc.syncNIP85Relay(ctx, wsURL, []nostr.PubKey{signerPK}, true); err != nil {
			t.Fatalf("pass %d failed: %v", pass, err)
		}
		svc.mu.RLock()
		cp = svc.nip85Backfills[wsURL]
		cur = svc.nip85Cursors[wsURL]
		svc.mu.RUnlock()
		if cp == nil {
			break
		}
	}
	if cp != nil || cur != int64(now-10) {
		t.Fatalf("expected backfill to finish with cursor %d, got cursor=%d checkpoint=%v", int64(now-10), cur, cp)
	}
	for _, ev := range events {
		if !persisted[ev.ID] {
			t.Fatalf("assertion at %d was never persisted", ev.CreatedAt)
		}
	}
}
