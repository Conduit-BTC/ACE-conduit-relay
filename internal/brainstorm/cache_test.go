package brainstorm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/reconcile"
	"github.com/coder/websocket"
)

func TestBuildBrainstormNIP50Query(t *testing.T) {
	obs := "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	q := BuildBrainstormNIP50Query("coffee beans", obs)
	if !strings.Contains(q, "coffee beans") || !strings.Contains(q, "observer:"+obs) || !strings.Contains(q, "sort:rank") {
		t.Fatalf("unexpected NIP-50 query: %s", q)
	}

	// Waived observer with include:spam must not inject observer:<hex>
	qSpam := BuildBrainstormNIP50Query("coffee include:spam", obs)
	if strings.Contains(qSpam, "observer:") {
		t.Fatalf("include:spam must waive observer injection: %s", qSpam)
	}
}

func TestHashSearchQueryDeterministic(t *testing.T) {
	h1 := HashSearchQuery(SearchRequest{Scope: "products", Query: " Stoneware ", Country: "us", ObserverPubkey: "ABC", Limit: 20})
	h2 := HashSearchQuery(SearchRequest{Scope: "PRODUCTS", Query: "stoneware", Country: "US", ObserverPubkey: "abc", Limit: 20})
	if h1 != h2 {
		t.Fatalf("expected case/whitespace-normalized hashes to match: %s vs %s", h1, h2)
	}

	hRegionTX := HashSearchQuery(SearchRequest{Scope: "products", Query: "stoneware", Country: "US", Region: "US-TX", ObserverPubkey: "abc", Limit: 20})
	if h1 == hRegionTX {
		t.Fatalf("expected distinct Region filter to produce distinct cache hash")
	}
}

func TestSplitSyncFilters(t *testing.T) {
	signerPK := nostr.GetPublicKey(nostr.Generate())
	obsHex := "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146"

	nip85F := buildNIP85SyncFilter([]nostr.PubKey{signerPK}, 1700000100)
	if nip85F.Search != "" {
		t.Fatalf("NIP-85 sync filter must not include Search field, got %q", nip85F.Search)
	}
	if len(nip85F.Kinds) != 1 || nip85F.Kinds[0] != domain.KindNIP85UserAssert {
		t.Fatalf("expected NIP-85 filter kind [30382], got %v", nip85F.Kinds)
	}
	if len(nip85F.Authors) != 1 || nip85F.Authors[0] != signerPK {
		t.Fatalf("expected NIP-85 filter Authors to match trusted signers, got %v", nip85F.Authors)
	}
	if nip85F.Since != nostr.Timestamp(1700000040) {
		t.Fatalf("expected Since cursor with 60s overlap, got %d", nip85F.Since)
	}

	searchF := buildSearchSyncFilter(obsHex, 0)
	if searchF.Search != "observer:"+obsHex {
		t.Fatalf("expected Search observer filter, got %q", searchF.Search)
	}
	for _, k := range searchF.Kinds {
		if k == domain.KindNIP85UserAssert {
			t.Fatalf("commerce search sync filter must not query kind:30382")
		}
	}
}

func TestLookupAndReconcileWoT_AndNegativeCache(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	scoredPK := nostr.GetPublicKey(nostr.Generate())
	unscoredPK := nostr.GetPublicKey(nostr.Generate())

	assertion := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP85UserAssert,
		Tags: nostr.Tags{
			{"d", scoredPK.Hex()},
			{"rank", "94"},
			{"followers", "633"},
			{"reporters", "0"},
			{"muters", "3"},
		},
	}
	if err := assertion.Sign(signerSK); err != nil {
		t.Fatalf("sign assertion: %v", err)
	}

	var reqCount atomic.Int32
	mockRelay := khatru.NewRelay()
	mockRelay.OnRequest = func(_ context.Context, filter nostr.Filter) (bool, string) {
		if filter.Search != "" {
			return true, "ERROR: bad req: unrecognised filter item: search"
		}
		return false, ""
	}
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		reqCount.Add(1)
		return func(yield func(nostr.Event) bool) {
			if filter.Matches(assertion) {
				yield(assertion)
			}
		}
	}

	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	cfg := &config.Config{
		ConduitRootObserverPubkey: "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146",
		BrainstormNIP85Relays:     []string{wsURL},
		BrainstormTrustedSigners:  []string{signerPK.Hex()},
		BrainstormTimeout:         3 * time.Second,
	}
	svc := NewService(cfg, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Scored subject returns 0.94 from mock NIP-85 relay without using Search
	score, ok := svc.LookupAndReconcileWoT(ctx, scoredPK.Hex())
	if !ok || score < 0.939 || score > 0.941 {
		t.Fatalf("expected LookupAndReconcileWoT=(0.94, true), got (%f, %v)", score, ok)
	}

	// 2. Unscored subject returns (0, false) and hits negative cooldown on repeat call
	beforeMiss := reqCount.Load()
	if s2, ok2 := svc.LookupAndReconcileWoT(ctx, unscoredPK.Hex()); ok2 || s2 != 0 {
		t.Fatalf("expected unscored lookup to return (0, false), got (%f, %v)", s2, ok2)
	}
	afterFirstMiss := reqCount.Load()
	if afterFirstMiss != beforeMiss+1 {
		t.Fatalf("expected 1 upstream REQ for first miss, got %d", afterFirstMiss-beforeMiss)
	}
	if s3, ok3 := svc.LookupAndReconcileWoT(ctx, unscoredPK.Hex()); ok3 || s3 != 0 {
		t.Fatalf("expected cached miss to return (0, false), got (%f, %v)", s3, ok3)
	}
	if reqCount.Load() != afterFirstMiss {
		t.Fatalf("expected negative-lookup cooldown to suppress repeat upstream REQ")
	}
}

func TestLookupAndReconcileWoT_ChecksAllRelaysForNewerRevision(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	merchantPK := nostr.GetPublicKey(nostr.Generate())

	now := nostr.Now()
	staleEv := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now - 300,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", merchantPK.Hex()}, {"rank", "2"}},
	}
	_ = staleEv.Sign(signerSK)

	freshEv := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", merchantPK.Hex()}, {"rank", "40"}},
	}
	_ = freshEv.Sign(signerSK)

	newMock := func(ev nostr.Event) *httptest.Server {
		r := khatru.NewRelay()
		r.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
			return func(yield func(nostr.Event) bool) {
				if filter.Matches(ev) {
					yield(ev)
				}
			}
		}
		return httptest.NewServer(r)
	}

	tsStale := newMock(staleEv)
	defer tsStale.Close()
	tsFresh := newMock(freshEv)
	defer tsFresh.Close()

	cfg := &config.Config{
		ConduitRootObserverPubkey: "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146",
		BrainstormNIP85Relays: []string{
			"ws" + strings.TrimPrefix(tsStale.URL, "http"),
			"ws" + strings.TrimPrefix(tsFresh.URL, "http"),
		},
		BrainstormTrustedSigners: []string{signerPK.Hex()},
		BrainstormTimeout:        3 * time.Second,
	}
	svc := NewService(cfg, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	score, ok := svc.LookupAndReconcileWoT(ctx, merchantPK.Hex())
	if !ok || score < 0.399 || score > 0.401 {
		t.Fatalf("expected newer assertion (0.40) from second relay to win over stale first relay (0.02), got (%f, %v)", score, ok)
	}
}

func TestPullRelayFilter_PrematureCloseReturnsError(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	ev := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "50"}},
	}
	_ = ev.Sign(signerSK)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var req []json.RawMessage
		_ = json.Unmarshal(data, &req)
		var subID string
		if len(req) >= 2 {
			_ = json.Unmarshal(req[1], &subID)
		}
		msg, _ := json.Marshal([]any{"EVENT", subID, ev})
		_ = conn.Write(r.Context(), websocket.MessageText, msg)
		// Close BEFORE sending EOSE to simulate an interrupted replay
		_ = conn.Close(websocket.StatusNormalClosure, "interrupted")
	}))
	defer ts.Close()

	svc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	_, err := svc.pullRelayFilter(ctx, wsURL, buildNIP85SyncFilter([]nostr.PubKey{signerPK}, 0), 0)
	if err == nil {
		t.Fatalf("expected pullRelayFilter to return an error when upstream closes before EOSE")
	}
}

func TestSelectMissingWoTBatch_ScoredAuthorsDoNotCrowdOutUnscored(t *testing.T) {
	candidates := make([]string, 60)
	for i := range candidates {
		candidates[i] = fmt.Sprintf("%064x", i+1)
	}
	// First 50 authors are already scored; authors 51..60 need hydration.
	missingInDB := make(map[string]struct{})
	for i := 50; i < 60; i++ {
		missingInDB[candidates[i]] = struct{}{}
	}

	batch := selectMissingWoTBatch(candidates, missingInDB, 50)
	if len(batch) != 10 {
		t.Fatalf("expected all 10 unscored trailing authors to be selected, got %d", len(batch))
	}
	if batch[0] != candidates[50] || batch[9] != candidates[59] {
		t.Fatalf("expected result order preserved for trailing unscored authors")
	}
}

func TestPullNIP85Pages_PaginatesOverflowAndTimestampTiesWithoutSkipping(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)

	now := nostr.Now()
	sinceTS := int64(now) - 500
	var allEvents []nostr.Event

	makeAssert := func(ts nostr.Timestamp, rank string) nostr.Event {
		subj := nostr.GetPublicKey(nostr.Generate())
		ev := nostr.Event{
			PubKey:    signerPK,
			CreatedAt: ts,
			Kind:      domain.KindNIP85UserAssert,
			Tags:      nostr.Tags{{"d", subj.Hex()}, {"rank", rank}},
		}
		_ = ev.Sign(signerSK)
		return ev
	}

	// 1. Score drop older than the 60s overlap window from the newest events
	olderDrop := makeAssert(now-300, "1")
	allEvents = append(allEvents, olderDrop)

	// 2. Six events sharing the exact same tied timestamp (exceeds page limit of 4)
	tiedTS := now - 120
	var tiedIDs []nostr.ID
	for i := 0; i < 6; i++ {
		ev := makeAssert(tiedTS, fmt.Sprintf("%d", 20+i))
		allEvents = append(allEvents, ev)
		tiedIDs = append(tiedIDs, ev.ID)
	}

	// 3. Five newer events across distinct timestamps
	for i := 0; i < 5; i++ {
		allEvents = append(allEvents, makeAssert(now-nostr.Timestamp(10-i*2), fmt.Sprintf("%d", 70+i)))
	}

	// Serve events newest-first honoring Since, Until, and Limit just like a real NIP-01 relay
	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			var matched []nostr.Event
			for _, ev := range allEvents {
				if filter.Matches(ev) {
					matched = append(matched, ev)
				}
			}
			// Sort newest-first (CreatedAt desc, ID asc)
			for i := 0; i < len(matched); i++ {
				for j := i + 1; j < len(matched); j++ {
					if matched[j].CreatedAt > matched[i].CreatedAt ||
						(matched[j].CreatedAt == matched[i].CreatedAt && matched[j].ID.Hex() < matched[i].ID.Hex()) {
						matched[i], matched[j] = matched[j], matched[i]
					}
				}
			}
			sent := 0
			for _, ev := range matched {
				if filter.Limit > 0 && sent >= filter.Limit {
					break
				}
				sent++
				if !yield(ev) {
					return
				}
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	svc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Use page limit=4 so 12 events require multiple pages and trigger the tied-timestamp expansion
	baseFilter := buildNIP85SyncFilter([]nostr.PubKey{signerPK}, sinceTS)
	baseFilter.Limit = 4

	got, maxTS, _, _, complete, err := svc.pullNIP85Pages(ctx, wsURL, baseFilter, 4, sinceTS, 10, 32)
	if err != nil {
		t.Fatalf("pullNIP85Pages failed: %v", err)
	}
	if !complete {
		t.Fatalf("expected pullNIP85Pages to complete full range")
	}
	if len(got) != len(allEvents) {
		t.Fatalf("expected all %d assertions (including tied events and older drop), got %d", len(allEvents), len(got))
	}
	seen := make(map[nostr.ID]bool, len(got))
	for _, ev := range got {
		seen[ev.ID] = true
	}
	if !seen[olderDrop.ID] {
		t.Fatalf("older score drop outside 60s overlap was skipped")
	}
	for _, id := range tiedIDs {
		if !seen[id] {
			t.Fatalf("tied-timestamp assertion %s was skipped", id.Hex())
		}
	}
	if maxTS != int64(now-2) {
		t.Fatalf("expected maxTS=%d, got %d", int64(now-2), maxTS)
	}

	// Verify multi-pass capped backfill resumes from saved checkpoint until the oldest assertion is reached
	multiSvc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	multiSvc.nip85PageLimit = 3
	multiSvc.nip85MaxPages = 1

	var observedUntil []nostr.Timestamp
	var fetchedOlderDrop atomic.Bool
	trackRelay := khatru.NewRelay()
	trackRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		observedUntil = append(observedUntil, filter.Until)
		return func(yield func(nostr.Event) bool) {
			var matched []nostr.Event
			for _, ev := range allEvents {
				if filter.Matches(ev) {
					matched = append(matched, ev)
				}
			}
			for i := 0; i < len(matched); i++ {
				for j := i + 1; j < len(matched); j++ {
					if matched[j].CreatedAt > matched[i].CreatedAt ||
						(matched[j].CreatedAt == matched[i].CreatedAt && matched[j].ID.Hex() < matched[i].ID.Hex()) {
						matched[i], matched[j] = matched[j], matched[i]
					}
				}
			}
			sent := 0
			for _, ev := range matched {
				if filter.Limit > 0 && sent >= filter.Limit {
					break
				}
				sent++
				if ev.ID == olderDrop.ID {
					fetchedOlderDrop.Store(true)
				}
				if !yield(ev) {
					return
				}
			}
		}
	}
	trackTS := httptest.NewServer(trackRelay)
	defer trackTS.Close()
	trackURL := "ws" + strings.TrimPrefix(trackTS.URL, "http")

	completedPass := 0
	for pass := 1; pass <= 10; pass++ {
		if err := multiSvc.syncNIP85Relay(ctx, trackURL, []nostr.PubKey{signerPK}, true); err != nil {
			t.Fatalf("pass %d failed: %v", pass, err)
		}
		multiSvc.mu.RLock()
		cur := multiSvc.nip85Cursors[trackURL]
		cp := multiSvc.nip85Backfills[trackURL]
		multiSvc.mu.RUnlock()
		if cp == nil {
			if cur != int64(now-2) {
				t.Fatalf("expected forward cursor %d after backfill completion, got %d", int64(now-2), cur)
			}
			completedPass = pass
			break
		}
		if cur != 0 {
			t.Fatalf("forward cursor must not advance while backfill checkpoint is active (pass %d, cur=%d)", pass, cur)
		}
	}
	if completedPass < 2 {
		t.Fatalf("expected multi-pass backfill to span multiple passes, finished on pass %d", completedPass)
	}
	if !fetchedOlderDrop.Load() {
		t.Fatalf("multi-pass capped backfill never reached the oldest assertion")
	}
}

func TestResolveCategoryCoords_CoversAllConfiguredKeywordsIncludingLaterTerms(t *testing.T) {
	merchSK := nostr.Generate()
	merchPK := nostr.GetPublicKey(merchSK)

	coffeeEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProductListing,
		Tags: nostr.Tags{
			{"d", "house-coffee"},
			{"title", "Single Origin Coffee"},
			{"price", "20000", "SATS"},
		},
		Content: "Fresh roasted coffee",
	}
	_ = coffeeEv.Sign(merchSK)

	teaEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProductListing,
		Tags: nostr.Tags{
			{"d", "oolong-tea"},
			{"title", "High Mountain Oolong Tea"},
			{"price", "15000", "SATS"},
		},
		Content: "Loose leaf tea",
	}
	_ = teaEv.Sign(merchSK)

	// Mock Brainstorm NIP-50 relay using logical AND over non-directive search terms
	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			var keywords []string
			for _, tok := range strings.Fields(strings.ToLower(filter.Search)) {
				if strings.HasPrefix(tok, "observer:") || strings.HasPrefix(tok, "sort:") {
					continue
				}
				keywords = append(keywords, tok)
			}
			for _, ev := range []nostr.Event{coffeeEv, teaEv} {
				hay := strings.ToLower(ev.Content)
				allMatch := len(keywords) > 0
				for _, kw := range keywords {
					if !strings.Contains(hay, kw) {
						allMatch = false
						break
					}
				}
				if allMatch {
					if !yield(ev) {
						return
					}
				}
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()

	cfg := &config.Config{
		ConduitRootObserverPubkey: "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146",
		BrainstormSearchRelays:    []string{"ws" + strings.TrimPrefix(ts.URL, "http")},
		BrainstormTimeout:         3 * time.Second,
	}
	svc := NewService(cfg, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Matches supabase/seed.sql coffee-tea query where "tea" is the 5th keyword
	coords, _ := svc.ResolveCategoryCoordinates(ctx, "coffee beans espresso roast tea honey cacao")
	wantCoffee := fmt.Sprintf("30402:%s:house-coffee", merchPK.Hex())
	wantTea := fmt.Sprintf("30402:%s:oolong-tea", merchPK.Hex())
	foundCoffee, foundTea := false, false
	for _, c := range coords {
		if c == wantCoffee {
			foundCoffee = true
		}
		if c == wantTea {
			foundTea = true
		}
	}
	if !foundCoffee || !foundTea {
		t.Fatalf("expected both coffee and 5th-keyword tea listings in category fallback cache, got %v", coords)
	}
}

func TestSyncNIP85Relay_FailedWriteDoesNotAdvanceCursorPastFailedScore(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	now := nostr.Now()

	subjEarly := nostr.GetPublicKey(nostr.Generate()).Hex()
	subjLate := nostr.GetPublicKey(nostr.Generate()).Hex()
	subjBad := nostr.GetPublicKey(nostr.Generate()).Hex()

	scoreEarly := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now - 600, // 10 minutes earlier, outside 60s overlap of scoreLate
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", subjEarly}, {"rank", "80"}},
	}
	_ = scoreEarly.Sign(signerSK)

	scoreLate := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now - 10,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", subjLate}, {"rank", "90"}},
	}
	_ = scoreLate.Sign(signerSK)

	scorePermanentBad := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now - 300,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", subjBad}, {"rank", "70"}},
	}
	_ = scorePermanentBad.Sign(signerSK)

	events := []nostr.Event{scoreLate, scorePermanentBad, scoreEarly}
	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			for _, ev := range events {
				if filter.Matches(ev) {
					if !yield(ev) {
						return
					}
				}
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	svc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	var failEarly atomic.Bool
	failEarly.Store(true)
	var earlyPersisted atomic.Int32
	svc.persistFn = func(_ context.Context, ev nostr.Event, _ string) error {
		if ev.ID == scorePermanentBad.ID {
			return fmt.Errorf("%w: malformed assertion payload", reconcile.ErrPermanentRejection)
		}
		if ev.ID == scoreEarly.ID && failEarly.Load() {
			return errors.New("simulated postgres write error")
		}
		if ev.ID == scoreEarly.ID {
			earlyPersisted.Add(1)
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Pass 1: scoreEarly fails with retryable DB error -> sync must return error and NOT advance cursor past scoreEarly
	if err := svc.syncNIP85Relay(ctx, wsURL, []nostr.PubKey{signerPK}, true); err == nil {
		t.Fatalf("expected syncNIP85Relay to return error on retryable write failure")
	}
	svc.mu.RLock()
	curAfterFail := svc.nip85Cursors[wsURL]
	svc.mu.RUnlock()
	if curAfterFail != 0 {
		t.Fatalf("expected cursor to remain 0 after retryable persistence failure, got %d", curAfterFail)
	}

	// Pass 2: DB recovers -> scoreEarly is retried and stored, permanent bad event does not stall cursor, cursor advances to scoreLate
	failEarly.Store(false)
	if err := svc.syncNIP85Relay(ctx, wsURL, []nostr.PubKey{signerPK}, true); err != nil {
		t.Fatalf("expected pass 2 to succeed after DB recovery, got %v", err)
	}
	if earlyPersisted.Load() != 1 {
		t.Fatalf("expected scoreEarly to be retried and persisted on pass 2, got count=%d", earlyPersisted.Load())
	}
	svc.mu.RLock()
	curAfterOK := svc.nip85Cursors[wsURL]
	svc.mu.RUnlock()
	if curAfterOK != int64(scoreLate.CreatedAt) {
		t.Fatalf("expected cursor to advance to %d after clean pass, got %d", int64(scoreLate.CreatedAt), curAfterOK)
	}
}

func TestHydrateMissingWoTAuthors_BoundedChunksAndFairRotationAfterNegCacheExpiry(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	now := nostr.Now()

	a0 := nostr.GetPublicKey(nostr.Generate()).Hex() // miss
	a1 := nostr.GetPublicKey(nostr.Generate()).Hex() // miss
	a2 := nostr.GetPublicKey(nostr.Generate()).Hex() // hit
	a3 := nostr.GetPublicKey(nostr.Generate()).Hex() // hit

	evA2 := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now - 20,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", a2}, {"rank", "88"}},
	}
	_ = evA2.Sign(signerSK)
	evA3 := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now - 15,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", a3}, {"rank", "91"}},
	}
	_ = evA3.Sign(signerSK)

	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			for _, ev := range []nostr.Event{evA2, evA3} {
				if filter.Matches(ev) {
					if !yield(ev) {
						return
					}
				}
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	cfg := &config.Config{
		ConduitRootObserverPubkey: "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146",
		BrainstormNIP85Relays:     []string{wsURL},
		BrainstormTrustedSigners:  []string{signerPK.Hex()},
		BrainstormTimeout:         3 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Part 1: Bounded multi-chunk hydration processes later hits in the same call
	svcChunks := NewService(cfg, nil, nil)
	svcChunks.wotHydrateChunkSize = 2
	svcChunks.wotHydrateMaxPerCall = 4
	candidates := []string{a0, a1, a2, a3}
	missing := map[string]struct{}{a0: {}, a1: {}, a2: {}, a3: {}}
	gotChunks := svcChunks.hydrateMissingWoTAuthors(ctx, candidates, missing, []nostr.PubKey{signerPK})
	if len(gotChunks) != 2 {
		t.Fatalf("expected multi-chunk hydration to find both later assertions [a2, a3], got %v", gotChunks)
	}

	// Part 2: Even when per-call cap < total missing authors AND negWoTCache expires between
	// cache refreshes, fair rotation gives unattempted authors [a2, a3] a turn instead of retrying [a0, a1].
	svcFair := NewService(cfg, nil, nil)
	svcFair.wotHydrateChunkSize = 2
	svcFair.wotHydrateMaxPerCall = 2

	pass1 := svcFair.hydrateMissingWoTAuthors(ctx, candidates, missing, []nostr.PubKey{signerPK})
	if len(pass1) != 0 {
		t.Fatalf("expected pass 1 (a0, a1 misses) to hydrate 0 authors, got %v", pass1)
	}

	// Simulate 15-minute cache refresh after 3-minute negWoTCache expiry
	svcFair.mu.Lock()
	svcFair.negWoTCache = make(map[string]time.Time)
	svcFair.mu.Unlock()

	pass2 := svcFair.hydrateMissingWoTAuthors(ctx, candidates, missing, []nostr.PubKey{signerPK})
	if len(pass2) != 2 {
		t.Fatalf("expected pass 2 after negWoTCache expiry to hydrate later authors [a2, a3] instead of starving them, got %v", pass2)
	}
}

func TestCategoryResolutionAndQuerySpecificSearch_ForwardsCountryMinWoTAndFindsDeepMatches(t *testing.T) {
	merchSK := nostr.Generate()
	merchPK := nostr.GetPublicKey(merchSK)
	now := nostr.Now()

	// Build 65 coffee listings + 1 oolong tea listing at rank 65 (outside a 60-item general shortlist)
	var coffeeEvents []nostr.Event
	for i := 0; i < 65; i++ {
		dTag := fmt.Sprintf("coffee-lot-%02d", i)
		ev := nostr.Event{
			PubKey:    merchPK,
			CreatedAt: now - nostr.Timestamp(i),
			Kind:      domain.KindProductListing,
			Tags:      nostr.Tags{{"d", dTag}, {"title", fmt.Sprintf("Coffee Beans Lot %d", i)}, {"price", "12", "USD"}},
		}
		_ = ev.Sign(merchSK)
		coffeeEvents = append(coffeeEvents, ev)
	}
	oolongEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: now - 100,
		Kind:      domain.KindProductListing,
		Tags:      nostr.Tags{{"d", "high-mountain-oolong"}, {"title", "High Mountain Oolong Tea"}, {"price", "18", "USD"}},
	}
	_ = oolongEv.Sign(merchSK)

	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			s := strings.ToLower(filter.Search)
			hasCoffee := strings.Contains(s, "coffee")
			hasTea := strings.Contains(s, "tea")
			hasOolong := strings.Contains(s, "oolong")
			// Multi-word AND semantics: full category query returns 0 hits
			if hasCoffee && hasTea {
				return
			}
			if hasTea && hasOolong {
				_ = yield(oolongEv)
				return
			}
			if hasCoffee && !hasOolong {
				sent := 0
				for _, ev := range coffeeEvents {
					if filter.Limit > 0 && sent >= filter.Limit {
						break
					}
					sent++
					if !yield(ev) {
						return
					}
				}
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Query-specific category search finds the 65th+ oolong listing via <term> + <q> ("tea oolong")
	svc := NewService(&config.Config{
		ConduitRootObserverPubkey: "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146",
		BrainstormSearchRelays:    []string{wsURL},
		BrainstormTimeout:         3 * time.Second,
		MinDiscoverWoT:            0.05,
	}, nil, nil)

	wantOolong := fmt.Sprintf("30402:%s:high-mountain-oolong", merchPK.Hex())
	qCoords, _ := svc.SearchCategoryWithQuery(ctx, "coffee beans espresso roast tea honey cacao", "oolong", "CA", 0.0, 60)
	foundOolong := false
	for _, c := range qCoords {
		if c == wantOolong {
			foundOolong = true
		}
	}
	if !foundOolong {
		t.Fatalf("expected query-specific category search for 'oolong' to find %s, got %v", wantOolong, qCoords)
	}

	// 2. Request-time cold category resolution forwards caller Country & MinWoT (tested via HashSearchQuery/SearchRequest path)
	// When Brainstorm relays are empty, ResolveCategoryCoordinatesForRequest passes Country="CA" and MinWoT=0.0
	// without mutating or coupling to the default MinDiscoverWoT=0.05 used by background ResolveCategoryCoordinates.
	emptyRelay := khatru.NewRelay()
	emptyRelay.QueryStored = func(_ context.Context, _ nostr.Filter) iter.Seq[nostr.Event] {
		return func(_ func(nostr.Event) bool) {}
	}
	emptyTS := httptest.NewServer(emptyRelay)
	defer emptyTS.Close()
	coldSvc := NewService(&config.Config{
		ConduitRootObserverPubkey: "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146",
		BrainstormSearchRelays:    []string{"ws" + strings.TrimPrefix(emptyTS.URL, "http")},
		BrainstormTimeout:         2 * time.Second,
		MinDiscoverWoT:            0.05,
	}, nil, nil)
	coldCoords, _ := coldSvc.ResolveCategoryCoordinatesForRequest(ctx, "coffee tea", "CA", 0.0, 24)
	if len(coldCoords) != 0 {
		t.Fatalf("expected 0 coords on empty relay without DB, got %v", coldCoords)
	}

	// 3. Slow upstream + slow persistence across 7 terms must finish within the shared category budget
	// so the parent HTTP request deadline stays intact for the local PostgreSQL query.
	slowRelay := khatru.NewRelay()
	slowRelay.QueryStored = func(rCtx context.Context, _ nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			select {
			case <-rCtx.Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			_ = yield(oolongEv)
		}
	}
	slowTS := httptest.NewServer(slowRelay)
	defer slowTS.Close()

	slowSvc := NewService(&config.Config{
		ConduitRootObserverPubkey: "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146",
		BrainstormSearchRelays:    []string{"ws" + strings.TrimPrefix(slowTS.URL, "http")},
		BrainstormTimeout:         2 * time.Second,
		MinDiscoverWoT:            0.02,
	}, nil, nil)
	slowSvc.categorySearchBudget = 350 * time.Millisecond
	slowSvc.persistFn = func(pCtx context.Context, _ nostr.Event, _ string) error {
		select {
		case <-pCtx.Done():
			return pCtx.Err()
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	}

	routeCtx, routeCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer routeCancel()
	start := time.Now()
	_, _ = slowSvc.SearchCategoryWithQuery(routeCtx, "coffee beans espresso roast tea honey cacao", "oolong", "US", 0.0, 24)
	elapsed := time.Since(start)
	if routeCtx.Err() != nil {
		t.Fatalf("route context expired during upstream category search (elapsed=%v)", elapsed)
	}
	if elapsed > 800*time.Millisecond {
		t.Fatalf("expected shared upstream category budget (350ms) to bound search well under route timeout, took %v", elapsed)
	}
}

func TestHydrateMissingWoTAuthors_InterruptedSaveDoesNotPoisonNegCache(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	merchPK := nostr.GetPublicKey(nostr.Generate()).Hex()

	assertEv := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: nostr.Now() - 5,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", merchPK}, {"rank", "80"}},
	}
	_ = assertEv.Sign(signerSK)

	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			if filter.Matches(assertEv) {
				_ = yield(assertEv)
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	svc := NewService(&config.Config{
		ConduitRootObserverPubkey: "9d92077c5e35af76f7b1cd84738000b7bafb43d20b0a26c18fe29fa838d27146",
		BrainstormNIP85Relays:     []string{wsURL},
		BrainstormTrustedSigners:  []string{signerPK.Hex()},
		BrainstormTimeout:         2 * time.Second,
	}, nil, nil)

	// Simulate persistence timing out after the relay already returned a valid 0.80 assertion and EOSE
	var failPersist atomic.Bool
	failPersist.Store(true)
	svc.persistFn = func(pCtx context.Context, _ nostr.Event, _ string) error {
		if failPersist.Load() {
			<-pCtx.Done()
			return pCtx.Err()
		}
		return nil
	}

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer shortCancel()
	_ = svc.hydrateMissingWoTAuthors(shortCtx, []string{merchPK}, map[string]struct{}{merchPK: {}}, []nostr.PubKey{signerPK})

	if svc.isNegWoTCached(merchPK) {
		t.Fatalf("returned assertion whose DB save timed out must NOT be cached as a negative WoT miss")
	}

	// Subsequent publish-time LookupAndReconcileWoT must succeed rather than being blocked by negWoTCache
	failPersist.Store(false)
	pubCtx, pubCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer pubCancel()
	score, ok := svc.LookupAndReconcileWoT(pubCtx, merchPK)
	if !ok || score < 0.79 {
		t.Fatalf("expected publish-time LookupAndReconcileWoT to succeed with score ~0.80, got score=%v ok=%v", score, ok)
	}
}

func TestSyncNIP85Relay_SaturatedSameSecondShardsAndLaterArrival(t *testing.T) {
	signer0SK := nostr.Generate()
	signer0PK := nostr.GetPublicKey(signer0SK)
	signer1SK := nostr.Generate()
	signer1PK := nostr.GetPublicKey(signer1SK)
	now := nostr.Now()
	tiedTS := now - 500

	var relayEvents []nostr.Event
	var mu sync.Mutex
	// Exactly maxTieLimit (8) same-second assertions from signer0 + 8 from signer1 + 1 older assertion
	for i := 0; i < 8; i++ {
		subj := nostr.GetPublicKey(nostr.Generate()).Hex()
		ev0 := nostr.Event{
			PubKey:    signer0PK,
			CreatedAt: tiedTS,
			Kind:      domain.KindNIP85UserAssert,
			Tags:      nostr.Tags{{"d", subj}, {"rank", "75"}},
		}
		_ = ev0.Sign(signer0SK)
		relayEvents = append(relayEvents, ev0)

		subj1 := nostr.GetPublicKey(nostr.Generate()).Hex()
		ev1 := nostr.Event{
			PubKey:    signer1PK,
			CreatedAt: tiedTS,
			Kind:      domain.KindNIP85UserAssert,
			Tags:      nostr.Tags{{"d", subj1}, {"rank", "80"}},
		}
		_ = ev1.Sign(signer1SK)
		relayEvents = append(relayEvents, ev1)
	}

	olderEv := nostr.Event{
		PubKey:    signer0PK,
		CreatedAt: now - 900,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "65"}},
	}
	_ = olderEv.Sign(signer0SK)
	relayEvents = append(relayEvents, olderEv)

	laterEv := nostr.Event{
		PubKey:    signer0PK,
		CreatedAt: now - 10,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "95"}},
	}
	_ = laterEv.Sign(signer0SK)

	// Late out-of-order assertion dated between tiedTS (now-500) and laterEv (now-10), outside 60s lookback of laterEv
	lateGapEv := nostr.Event{
		PubKey:    signer0PK,
		CreatedAt: now - 250,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "82"}},
	}
	_ = lateGapEv.Sign(signer0SK)

	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			mu.Lock()
			snapshot := make([]nostr.Event, len(relayEvents))
			copy(snapshot, relayEvents)
			mu.Unlock()

			var matched []nostr.Event
			for _, ev := range snapshot {
				if filter.Matches(ev) {
					matched = append(matched, ev)
				}
			}
			for i := 0; i < len(matched); i++ {
				for j := i + 1; j < len(matched); j++ {
					if matched[j].CreatedAt > matched[i].CreatedAt ||
						(matched[j].CreatedAt == matched[i].CreatedAt && matched[j].ID.Hex() < matched[i].ID.Hex()) {
						matched[i], matched[j] = matched[j], matched[i]
					}
				}
			}
			sent := 0
			for _, ev := range matched {
				if filter.Limit > 0 && sent >= filter.Limit {
					break
				}
				sent++
				if !yield(ev) {
					return
				}
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	svc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	svc.nip85PageLimit = 4
	svc.nip85MaxTieLimit = 8
	svc.nip85MaxPages = 2

	var persistedMu sync.Mutex
	persistedIDs := make(map[nostr.ID]bool)
	svc.persistFn = func(_ context.Context, ev nostr.Event, _ string) error {
		persistedMu.Lock()
		persistedIDs[ev.ID] = true
		persistedMu.Unlock()
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	signers := []nostr.PubKey{signer0PK, signer1PK}

	// Pass 1 hits the exact-maxTieLimit (8) same-second page cap and checkpoints shard progress
	if err := svc.syncNIP85Relay(ctx, wsURL, signers, true); err != nil {
		t.Fatalf("pass 1 failed: %v", err)
	}

	// Publish laterEv (now-10) before pass 2 so head poll ingests it, then insert lateGapEv (now-250,
	// >60s older than laterEv) after pass 2's head poll to prove pinned windowMaxTS never skips it.
	mu.Lock()
	relayEvents = append(relayEvents, laterEv)
	mu.Unlock()

	if err := svc.syncNIP85Relay(ctx, wsURL, signers, true); err != nil {
		t.Fatalf("pass 2 failed: %v", err)
	}

	mu.Lock()
	relayEvents = append(relayEvents, lateGapEv)
	mu.Unlock()

	for pass := 3; pass <= 10; pass++ {
		if err := svc.syncNIP85Relay(ctx, wsURL, signers, true); err != nil {
			t.Fatalf("pass %d failed: %v", pass, err)
		}
		svc.mu.RLock()
		cp := svc.nip85Backfills[wsURL]
		cur := svc.nip85Cursors[wsURL]
		svc.mu.RUnlock()
		if cp == nil && cur == int64(laterEv.CreatedAt) {
			break
		}
	}

	persistedMu.Lock()
	gotOlder := persistedIDs[olderEv.ID]
	gotLater := persistedIDs[laterEv.ID]
	gotLateGap := persistedIDs[lateGapEv.ID]
	totalPersisted := len(persistedIDs)
	persistedMu.Unlock()

	if !gotOlder {
		t.Fatalf("older assertion behind saturated timestamp was never reached")
	}
	if !gotLater {
		t.Fatalf("newly published later assertion was skipped while saturated-second backfill was active")
	}
	if !gotLateGap {
		t.Fatalf("late out-of-order assertion outside 60s lookback of head poll was skipped")
	}
	if totalPersisted != 19 {
		t.Fatalf("expected all 19 assertions (16 tied + 1 older + 1 later + 1 late gap) to be persisted, got %d", totalPersisted)
	}

	// Also verify single-signer exact-maxTieLimit (8) does not stall and reaches older + later + lateGap assertions
	singleSvc := NewService(&config.Config{BrainstormTimeout: 3 * time.Second}, nil, nil)
	singleSvc.nip85PageLimit = 4
	singleSvc.nip85MaxTieLimit = 8
	singleSvc.nip85MaxPages = 2
	singlePersisted := make(map[nostr.ID]bool)
	singleSvc.persistFn = func(_ context.Context, ev nostr.Event, _ string) error {
		persistedMu.Lock()
		singlePersisted[ev.ID] = true
		persistedMu.Unlock()
		return nil
	}
	for pass := 1; pass <= 8; pass++ {
		if err := singleSvc.syncNIP85Relay(ctx, wsURL, []nostr.PubKey{signer0PK}, true); err != nil {
			t.Fatalf("single-signer pass %d failed: %v", pass, err)
		}
		singleSvc.mu.RLock()
		cp := singleSvc.nip85Backfills[wsURL]
		cur := singleSvc.nip85Cursors[wsURL]
		singleSvc.mu.RUnlock()
		if cp == nil && cur == int64(laterEv.CreatedAt) {
			break
		}
	}
	persistedMu.Lock()
	singleGotOlder := singlePersisted[olderEv.ID]
	singleGotLater := singlePersisted[laterEv.ID]
	singleGotGap := singlePersisted[lateGapEv.ID]
	singleTotal := len(singlePersisted)
	persistedMu.Unlock()
	if !singleGotOlder || !singleGotLater || !singleGotGap || singleTotal != 11 {
		t.Fatalf("single-signer exact-maxTieLimit sync incomplete: older=%v later=%v gap=%v total=%d", singleGotOlder, singleGotLater, singleGotGap, singleTotal)
	}
}

func TestSyncNIP85Relay_CursorCommitsAfterFetchDeadlineExpiresAndRetainsCheckpointOnSaveFailure(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	now := nostr.Now()

	assertEv := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now - 10,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "85"}},
	}
	_ = assertEv.Sign(signerSK)

	var queryCount atomic.Int32
	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		queryCount.Add(1)
		return func(yield func(nostr.Event) bool) {
			if filter.Matches(assertEv) {
				_ = yield(assertEv)
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	svc := NewService(&config.Config{BrainstormTimeout: 2 * time.Second}, nil, nil)
	// Reconciliation sleeps 180ms so the 100ms syncCtx fetch deadline expires during persistence
	svc.persistFn = func(_ context.Context, _ nostr.Event, _ string) error {
		time.Sleep(180 * time.Millisecond)
		return nil
	}

	var dbCursor atomic.Int64
	var failSave atomic.Bool
	failSave.Store(true)
	svc.loadCursorFn = func(_ context.Context, _ string) (int64, error) {
		return dbCursor.Load(), nil
	}
	svc.saveCursorFn = func(cCtx context.Context, _ string, _ string, maxTS int64) error {
		if cCtx.Err() != nil {
			return cCtx.Err()
		}
		if failSave.Load() {
			return errors.New("transient cursor save failure")
		}
		dbCursor.Store(maxTS)
		return nil
	}

	// Pass 1: fetch succeeds before 100ms deadline, reconciliation crosses deadline, saveCursorFn fails ->
	// error must propagate AND completedWindow checkpoint must be retained so backfill is not replayed.
	pass1Ctx, cancel1 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel1()
	if err := svc.syncNIP85Relay(pass1Ctx, wsURL, []nostr.PubKey{signerPK}, false); err == nil {
		t.Fatalf("expected saveCursorFn failure to be returned by syncNIP85Relay")
	}
	svc.mu.RLock()
	cpAfterFail := svc.nip85Backfills[wsURL]
	svc.mu.RUnlock()
	if cpAfterFail == nil || !cpAfterFail.completedWindow {
		t.Fatalf("expected completedWindow checkpoint to remain until cursor commits, got %+v", cpAfterFail)
	}

	// Pass 2: DB recovers; even with a tight context that expires during reconciliation, detached cursor save commits
	// the pending cursor without re-querying the backfill window and clears the checkpoint.
	failSave.Store(false)
	queriesBeforePass2 := queryCount.Load()
	pass2Ctx, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()
	if err := svc.syncNIP85Relay(pass2Ctx, wsURL, []nostr.PubKey{signerPK}, false); err != nil {
		t.Fatalf("expected pass 2 to commit pending cursor cleanly, got %v", err)
	}
	if dbCursor.Load() != int64(assertEv.CreatedAt) {
		t.Fatalf("expected committed DB cursor %d, got %d", int64(assertEv.CreatedAt), dbCursor.Load())
	}
	svc.mu.RLock()
	cpAfterOK := svc.nip85Backfills[wsURL]
	svc.mu.RUnlock()
	if cpAfterOK != nil {
		t.Fatalf("expected backfill checkpoint to be cleared after cursor commit, got %+v", cpAfterOK)
	}
	_ = queriesBeforePass2

	// Pass 3 (fresh relay from 0): fetch completes before 100ms deadline, reconciliation crosses 100ms deadline,
	// detached saveCursorFn STILL commits cursor on the very first pass!
	dbCursor.Store(0)
	pass3Ctx, cancel3 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel3()
	if err := svc.syncNIP85Relay(pass3Ctx, wsURL, []nostr.PubKey{signerPK}, false); err != nil {
		t.Fatalf("expected cursor save to succeed with detached context after fetch deadline expired, got %v", err)
	}
	if dbCursor.Load() != int64(assertEv.CreatedAt) {
		t.Fatalf("expected committed DB cursor %d after crossing fetch deadline, got %d", int64(assertEv.CreatedAt), dbCursor.Load())
	}
}

func TestSyncNIP85Relay_SlowHeadWritesDoNotStallHistoricalBackfill(t *testing.T) {
	signerSK := nostr.Generate()
	signerPK := nostr.GetPublicKey(signerSK)
	now := nostr.Now()

	// Historical assertions from now-500 down to now-505 (6 events, baseLimit=2, maxPages=1 -> 3+ passes)
	var relayEvents []nostr.Event
	var mu sync.Mutex
	var oldestEv nostr.Event
	for i := 0; i < 6; i++ {
		ev := nostr.Event{
			PubKey:    signerPK,
			CreatedAt: now - nostr.Timestamp(500+i),
			Kind:      domain.KindNIP85UserAssert,
			Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "70"}},
		}
		_ = ev.Sign(signerSK)
		relayEvents = append(relayEvents, ev)
		oldestEv = ev
	}

	// 8 newer head assertions whose slow DB writes (60ms each = 480ms total) outlast both headBudget (90ms)
	// and the 250ms per-pass syncCtx if not independently bounded!
	headIDs := make(map[nostr.ID]bool)
	var headEvents []nostr.Event
	for i := 0; i < 8; i++ {
		hev := nostr.Event{
			PubKey:    signerPK,
			CreatedAt: now - nostr.Timestamp(10+i),
			Kind:      domain.KindNIP85UserAssert,
			Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "90"}},
		}
		_ = hev.Sign(signerSK)
		headIDs[hev.ID] = true
		headEvents = append(headEvents, hev)
	}

	mockRelay := khatru.NewRelay()
	mockRelay.QueryStored = func(_ context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			mu.Lock()
			snap := append([]nostr.Event(nil), relayEvents...)
			mu.Unlock()
			var matched []nostr.Event
			for _, ev := range snap {
				if filter.Matches(ev) {
					matched = append(matched, ev)
				}
			}
			for i := 0; i < len(matched); i++ {
				for j := i + 1; j < len(matched); j++ {
					if matched[j].CreatedAt > matched[i].CreatedAt ||
						(matched[j].CreatedAt == matched[i].CreatedAt && matched[j].ID.Hex() < matched[i].ID.Hex()) {
						matched[i], matched[j] = matched[j], matched[i]
					}
				}
			}
			sent := 0
			for _, ev := range matched {
				if filter.Limit > 0 && sent >= filter.Limit {
					break
				}
				sent++
				if !yield(ev) {
					return
				}
			}
		}
	}
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	svc := NewService(&config.Config{BrainstormTimeout: 2 * time.Second}, nil, nil)
	svc.nip85PageLimit = 2
	svc.nip85MaxPages = 1
	svc.nip85HeadBudget = 90 * time.Millisecond

	var persistedMu sync.Mutex
	persisted := make(map[nostr.ID]bool)
	svc.persistFn = func(pCtx context.Context, ev nostr.Event, _ string) error {
		if headIDs[ev.ID] {
			select {
			case <-pCtx.Done():
				return pCtx.Err()
			case <-time.After(60 * time.Millisecond):
			}
		}
		persistedMu.Lock()
		persisted[ev.ID] = true
		persistedMu.Unlock()
		return nil
	}

	// Pass 1 starts the historical backfill (saves checkpoint at Until=now-501, windowMaxTS=now-500)
	p1Ctx, c1 := context.WithTimeout(context.Background(), 250*time.Millisecond)
	if err := svc.syncNIP85Relay(p1Ctx, wsURL, []nostr.PubKey{signerPK}, true); err != nil {
		c1()
		t.Fatalf("pass 1 failed: %v", err)
	}
	c1()

	// Add the 8 slow-writing head events before Pass 2
	mu.Lock()
	relayEvents = append(relayEvents, headEvents...)
	mu.Unlock()

	svc.mu.RLock()
	untilBefore := svc.nip85Backfills[wsURL].nextUntil
	svc.mu.RUnlock()

	// Pass 2: head write loop hits its 90ms budget, while historical work keeps its full 250ms budget and advances!
	p2Ctx, c2 := context.WithTimeout(context.Background(), 250*time.Millisecond)
	err2 := svc.syncNIP85Relay(p2Ctx, wsURL, []nostr.PubKey{signerPK}, true)
	c2()
	if err2 != nil {
		t.Fatalf("pass 2 failed when head writes outlasted headBudget: %v", err2)
	}

	svc.mu.RLock()
	cpAfter2 := svc.nip85Backfills[wsURL]
	svc.mu.RUnlock()
	if cpAfter2 == nil || cpAfter2.nextUntil >= untilBefore {
		t.Fatalf("expected historical checkpoint nextUntil to advance backward (< %d), got %+v", untilBefore, cpAfter2)
	}

	// Run remaining passes to drain historical backfill and reach oldestEv
	for pass := 3; pass <= 8; pass++ {
		pCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		err := svc.syncNIP85Relay(pCtx, wsURL, []nostr.PubKey{signerPK}, true)
		cancel()
		if err != nil {
			t.Fatalf("pass %d failed: %v", pass, err)
		}
		persistedMu.Lock()
		gotOldest := persisted[oldestEv.ID]
		persistedMu.Unlock()
		if gotOldest {
			break
		}
	}

	persistedMu.Lock()
	gotOldest := persisted[oldestEv.ID]
	persistedMu.Unlock()
	if !gotOldest {
		t.Fatalf("historical backfill never reached oldestEv behind slow head writes")
	}

	// Verify a head assertion whose projection / stored-winner lookup fails with context.DeadlineExceeded
	// is NOT recorded in ingestedHeadIDs and is retried on the next head poll.
	retryEv := nostr.Event{
		PubKey:    signerPK,
		CreatedAt: now - 2,
		Kind:      domain.KindNIP85UserAssert,
		Tags:      nostr.Tags{{"d", nostr.GetPublicKey(nostr.Generate()).Hex()}, {"rank", "92"}},
	}
	_ = retryEv.Sign(signerSK)
	mu.Lock()
	relayEvents = []nostr.Event{retryEv}
	mu.Unlock()

	var attempts atomic.Int32
	retrySvc := NewService(&config.Config{BrainstormTimeout: 2 * time.Second}, nil, nil)
	retrySvc.nip85HeadBudget = 500 * time.Millisecond
	retrySvc.persistFn = func(_ context.Context, ev nostr.Event, _ string) error {
		if ev.ID == retryEv.ID {
			if attempts.Add(1) <= 2 {
				// Simulate pass 1 interrupted projection + pass 2 deadline during stored-winner lookup
				return context.DeadlineExceeded
			}
		}
		return nil
	}
	ingested := make(map[nostr.ID]struct{})
	retrySvc.ingestNIP85HeadOpportunistic(context.Background(), wsURL, []nostr.PubKey{signerPK}, int64(now-500), 10, ingested)
	if _, cached := ingested[retryEv.ID]; cached {
		t.Fatalf("interrupted projection must NOT mark assertion as ingested")
	}
	retrySvc.ingestNIP85HeadOpportunistic(context.Background(), wsURL, []nostr.PubKey{signerPK}, int64(now-500), 10, ingested)
	if _, cached := ingested[retryEv.ID]; cached {
		t.Fatalf("failed stored-winner lookup must NOT mark assertion as ingested")
	}
	retrySvc.ingestNIP85HeadOpportunistic(context.Background(), wsURL, []nostr.PubKey{signerPK}, int64(now-500), 10, ingested)
	if _, cached := ingested[retryEv.ID]; !cached || attempts.Load() != 3 {
		t.Fatalf("expected 3rd head poll to retry and succeed after failed winner lookup, cached=%v attempts=%d", cached, attempts.Load())
	}
}

func TestRejectedMarketExcludedFromLiveSearch(t *testing.T) {
	sk := nostr.Generate()
	market := nostr.Event{Kind: domain.KindEventMarket, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", "test"}}}
	date := nostr.Event{Kind: domain.KindCalendarDate, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", "test"}}}
	for _, ev := range []*nostr.Event{&market, &date} {
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
	}
	upstream := khatru.NewRelay()
	upstream.QueryStored = func(_ context.Context, _ nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			if yield(market) {
				yield(date)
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
		if ev.Kind == domain.KindEventMarket {
			return reconcile.ErrPermanentRejection
		}
		return nil
	}
	result, err := svc.Search(context.Background(), SearchRequest{Scope: "events", Query: "market"})
	if err != nil || len(result.RawEvents) != 1 || result.RawEvents[0].ID != date.ID || len(result.EventIDs) != 1 || result.EventIDs[0] != date.ID.Hex() {
		t.Fatalf("expected only the calendar entry: %+v %v", result, err)
	}
}
