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
