package brainstorm

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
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

	got, maxTS, complete, err := svc.pullNIP85Pages(ctx, wsURL, baseFilter, sinceTS, 10, 32)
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

	// Verify incomplete pagination (maxPages=1) reports complete=false so cursor is not advanced
	_, _, partialComplete, pErr := svc.pullNIP85Pages(ctx, wsURL, baseFilter, sinceTS, 1, 32)
	if pErr != nil {
		t.Fatalf("unexpected error on page-capped pull: %v", pErr)
	}
	if partialComplete {
		t.Fatalf("expected complete=false when maxPages is exhausted before draining range")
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
	coords := svc.resolveCategoryCoords(ctx, "coffee beans espresso roast tea honey cacao")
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
