package brainstorm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/reconcile"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
	"github.com/jackc/pgx/v5/pgxpool"
)

type SearchRequest struct {
	Scope          string // "all", "products", "merchants", "events", "category", "ws_nip50"
	Query          string
	Category       string
	ProductFormat  string // optional "digital" | "physical"
	MerchantPubkey string
	MarketCoord    string
	ObserverPubkey string
	Country        string
	Region         string
	MinWoT         float64
	Limit          int
}

type SearchResult struct {
	RequestedObserverPubkey string        `json:"requested_observer_pubkey,omitempty"`
	ObserverFallback        bool          `json:"observer_fallback"`
	Source                  string        `json:"source"` // "cache_fresh", "brainstorm_live", "brainstorm_empty", "cache_stale_fallback", "postgres_local_fallback"
	ObserverPubkey          string        `json:"observer_pubkey"`
	EventIDs                []string      `json:"event_ids,omitempty"`
	Coordinates             []string      `json:"coordinates,omitempty"`
	MatchedPubkeys          []string      `json:"matched_pubkeys,omitempty"`
	RawEvents               []nostr.Event `json:"raw_events,omitempty"`
}

type relayHealth struct {
	failures  int
	openUntil time.Time
}

type nip85BackfillState struct {
	windowSinceTS   int64
	windowMaxTS     int64
	nextUntil       nostr.Timestamp
	nextLimit       int
	tieTS           int64
	tieAuthorIdx    int
	capLimit        int
	pendingShort    int
	pendingShardMax int
	completedWindow bool
	ingestedHeadIDs map[nostr.ID]struct{}
}

type Service struct {
	cfg                  *config.Config
	db                   *pgxpool.Pool
	reconciler           *reconcile.Reconciler
	mu                   sync.RWMutex
	breaker              map[string]*relayHealth
	negWoTCache          map[string]time.Time
	wotAttemptedAt       map[string]time.Time
	nip85Cursors         map[string]int64
	nip85Backfills       map[string]*nip85BackfillState
	nip85PageLimit       int
	nip85MaxPages        int
	nip85MaxTieLimit     int
	nip85HeadBudget      time.Duration
	nip85WriteBudget     time.Duration
	wotHydrateChunkSize  int
	wotHydrateMaxPerCall int
	categorySearchBudget time.Duration
	persistFn            func(ctx context.Context, ev nostr.Event, originRelay string) error
	loadCursorFn         func(ctx context.Context, relayURL string) (int64, error)
	saveCursorFn         func(ctx context.Context, relayURL, role string, maxTS int64) error
}

const (
	negWoTCooldownTTL           = 3 * time.Minute
	defaultWoTHydrateChunk      = 50
	defaultWoTHydrateMaxBatch   = 200
	defaultCategorySearchBudget = 4 * time.Second
	defaultNIP85HeadBudget      = 3 * time.Second
	defaultNIP85WriteBudget     = 10 * time.Second
)

func NewService(cfg *config.Config, db *pgxpool.Pool, reconciler *reconcile.Reconciler) *Service {
	return &Service{
		cfg:            cfg,
		db:             db,
		reconciler:     reconciler,
		breaker:        make(map[string]*relayHealth),
		negWoTCache:    make(map[string]time.Time),
		wotAttemptedAt: make(map[string]time.Time),
		nip85Cursors:   make(map[string]int64),
		nip85Backfills: make(map[string]*nip85BackfillState),
	}
}

// BuildBrainstormNIP50Query formats a NIP-50 search string using Brainstorm's SearchOverTrust grammar:
// `<query> observer:<64-hex> sort:rank` (see NosFabrica/vespa-relay & search.brainstorm.world).
func BuildBrainstormNIP50Query(rawQuery string, observerHex string) string {
	clean := strings.TrimSpace(rawQuery)
	lower := strings.ToLower(clean)

	var parts []string
	if clean != "" {
		parts = append(parts, clean)
	}
	if observerHex != "" && nostr.IsValid32ByteHex(observerHex) && !strings.Contains(lower, "observer:") && !strings.Contains(lower, "include:spam") {
		parts = append(parts, "observer:"+strings.ToLower(observerHex))
	}
	if !strings.Contains(lower, "sort:") {
		parts = append(parts, "sort:rank")
	}
	return strings.Join(parts, " ")
}

func HashSearchQuery(req SearchRequest) string {
	norm := fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s|%s|%.4f|%d",
		strings.ToLower(req.Scope),
		strings.ToLower(strings.TrimSpace(req.ObserverPubkey)),
		strings.ToLower(strings.TrimSpace(req.Query)),
		strings.ToLower(strings.TrimSpace(req.Category)),
		strings.ToLower(strings.TrimSpace(req.ProductFormat)),
		strings.ToLower(strings.TrimSpace(req.MerchantPubkey)),
		strings.TrimSpace(req.MarketCoord),
		strings.ToUpper(strings.TrimSpace(req.Country)),
		strings.ToUpper(strings.TrimSpace(req.Region)),
		req.MinWoT,
		req.Limit,
	)
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// StartBackgroundSync periodically pulls NIP-85 WoT assertions (30382), profiles (0),
// store tags (1985), and NIP-99/OpenMarkets listings (30402, 30406, 30409, 30410) from Brainstorm.
func (s *Service) StartBackgroundSync(ctx context.Context) {
	if s.cfg == nil || s.cfg.BrainstormSyncInterval <= 0 {
		return
	}
	ticker := time.NewTicker(s.cfg.BrainstormSyncInterval)
	defer ticker.Stop()

	s.runSyncPass(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runSyncPass(ctx)
		}
	}
}

// StartCategoryPreloader warms predefined Brainstorm category searches (`public.category_feeds`)
// in the background for instant homepage and category browsing.
func (s *Service) StartCategoryPreloader(ctx context.Context) {
	if s.cfg == nil || s.cfg.BrainstormCategoryPreloadInt <= 0 {
		return
	}
	ticker := time.NewTicker(s.cfg.BrainstormCategoryPreloadInt)
	defer ticker.Stop()

	s.preloadCategories(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.preloadCategories(ctx)
		}
	}
}

func (s *Service) preloadCategories(ctx context.Context) {
	if s.db == nil {
		return
	}
	rows, err := s.db.Query(ctx, `
		SELECT slug, brainstorm_query
		FROM public.category_feeds
		WHERE is_active = TRUE
		ORDER BY sort_order ASC`)
	if err != nil {
		return
	}
	type catRow struct{ slug, q string }
	var cats []catRow
	for rows.Next() {
		var c catRow
		if rows.Scan(&c.slug, &c.q) == nil {
			cats = append(cats, c)
		}
	}
	rows.Close()

	for _, c := range cats {
		coords, _ := s.ResolveCategoryCoordinates(ctx, c.q)
		if len(coords) > 0 {
			_, _ = s.db.Exec(ctx, `
				UPDATE public.category_feeds
				SET cached_listing_coordinates = $2, last_preloaded_at = NOW(), updated_at = NOW()
				WHERE slug = $1`, c.slug, coords)
		}
	}
}

// ResolveCategoryCoordinates executes the category query for background preloading (shopper-independent)
// and falls back to round-robin per-keyword union when Brainstorm's multi-word AND query returns no results.
func (s *Service) ResolveCategoryCoordinates(ctx context.Context, query string) ([]string, string) {
	if s == nil || s.cfg == nil {
		return nil, "category_empty"
	}
	return s.ResolveCategoryCoordinatesForRequest(ctx, query, "", s.cfg.MinDiscoverWoT, 60)
}

func (s *Service) effectiveCategorySearchBudget() time.Duration {
	if s != nil && s.categorySearchBudget > 0 {
		return s.categorySearchBudget
	}
	return defaultCategorySearchBudget
}

// ResolveCategoryCoordinatesForRequest resolves category coordinates using the caller's shopper country,
// minimum WoT floor, and candidate limit across both the full query and per-keyword fallback paths,
// bounded by a single shared upstream budget shorter than the HTTP route deadline.
func (s *Service) ResolveCategoryCoordinatesForRequest(ctx context.Context, query, country string, minWoT float64, limit int) ([]string, string) {
	if s == nil || s.cfg == nil {
		return nil, "category_empty"
	}
	if limit <= 0 {
		limit = 60
	}
	budgetCtx, cancel := context.WithTimeout(ctx, s.effectiveCategorySearchBudget())
	defer cancel()

	res, err := s.Search(budgetCtx, SearchRequest{
		Scope:          "category",
		Query:          query,
		Country:        country,
		ObserverPubkey: s.cfg.ConduitRootObserverPubkey,
		MinWoT:         minWoT,
		Limit:          limit,
	})
	if err == nil && len(res.Coordinates) > 0 {
		return res.Coordinates, res.Source
	}
	terms := uniqueSearchTerms(query)
	if len(terms) <= 1 || budgetCtx.Err() != nil {
		if err == nil && res != nil {
			return nil, res.Source
		}
		return nil, "category_empty"
	}
	perTermLimit := 20
	if limit > perTermLimit {
		perTermLimit = limit
	}
	var resMu sync.Mutex
	termResults := make([][]string, len(terms))
	termSources := make([]string, len(terms))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for idx, term := range terms {
		if budgetCtx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(i int, kw string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-budgetCtx.Done():
				return
			}
			tRes, tErr := s.Search(budgetCtx, SearchRequest{
				Scope:          "category",
				Query:          kw,
				Country:        country,
				ObserverPubkey: s.cfg.ConduitRootObserverPubkey,
				MinWoT:         minWoT,
				Limit:          perTermLimit,
			})
			if tErr == nil && len(tRes.Coordinates) > 0 {
				resMu.Lock()
				termResults[i] = tRes.Coordinates
				termSources[i] = tRes.Source
				resMu.Unlock()
			}
		}(idx, term)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-budgetCtx.Done():
	}

	resMu.Lock()
	termLists := make([][]string, 0, len(terms))
	source := "category_term_union"
	for i := range terms {
		if len(termResults[i]) > 0 {
			termLists = append(termLists, termResults[i])
			if termSources[i] != "" {
				source = termSources[i]
			}
		}
	}
	resMu.Unlock()
	return mergeCategoryTermCoords(termLists, limit), source
}

// SearchCategoryWithQuery executes a query-specific category search (<category term> + <q>)
// using the caller's country and minWoT floor within a single shared upstream budget so
// local PostgreSQL queries always retain headroom inside the HTTP route deadline.
func (s *Service) SearchCategoryWithQuery(ctx context.Context, categoryQuery, shopperQuery, country string, minWoT float64, limit int) ([]string, string) {
	if s == nil || s.cfg == nil {
		return nil, "category_query"
	}
	q := strings.TrimSpace(shopperQuery)
	if q == "" {
		return s.ResolveCategoryCoordinatesForRequest(ctx, categoryQuery, country, minWoT, limit)
	}
	if limit <= 0 {
		limit = 60
	}
	budgetCtx, cancel := context.WithTimeout(ctx, s.effectiveCategorySearchBudget())
	defer cancel()

	terms := uniqueSearchTerms(categoryQuery)
	if len(terms) <= 1 {
		combined := q
		if len(terms) == 1 && !strings.EqualFold(terms[0], q) {
			combined = terms[0] + " " + q
		}
		res, err := s.Search(budgetCtx, SearchRequest{
			Scope:          "category",
			Query:          combined,
			Country:        country,
			ObserverPubkey: s.cfg.ConduitRootObserverPubkey,
			MinWoT:         minWoT,
			Limit:          limit,
		})
		if err == nil && res != nil {
			return res.Coordinates, res.Source
		}
		return nil, "category_query"
	}

	var resMu sync.Mutex
	termResults := make([][]string, len(terms))
	termSources := make([]string, len(terms))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for idx, term := range terms {
		if budgetCtx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(i int, kw string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-budgetCtx.Done():
				return
			}
			combined := kw + " " + q
			if strings.EqualFold(kw, q) {
				combined = q
			}
			tRes, tErr := s.Search(budgetCtx, SearchRequest{
				Scope:          "category",
				Query:          combined,
				Country:        country,
				ObserverPubkey: s.cfg.ConduitRootObserverPubkey,
				MinWoT:         minWoT,
				Limit:          limit,
			})
			if tErr == nil && len(tRes.Coordinates) > 0 {
				resMu.Lock()
				termResults[i] = tRes.Coordinates
				termSources[i] = tRes.Source
				resMu.Unlock()
			}
		}(idx, term)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-budgetCtx.Done():
	}

	resMu.Lock()
	termLists := make([][]string, 0, len(terms))
	source := "category_query_union"
	for i := range terms {
		if len(termResults[i]) > 0 {
			termLists = append(termLists, termResults[i])
			if termSources[i] != "" {
				source = termSources[i]
			}
		}
	}
	resMu.Unlock()
	return mergeCategoryTermCoords(termLists, max(limit, 100)), source
}

// UniqueSearchTerms splits a whitespace-delimited query into lowercase unique tokens in order.
func UniqueSearchTerms(query string) []string {
	return uniqueSearchTerms(query)
}

func uniqueSearchTerms(query string) []string {
	raw := strings.Fields(query)
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, term := range raw {
		key := strings.ToLower(term)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, term)
	}
	return out
}

func mergeCategoryTermCoords(termLists [][]string, maxCoords int) []string {
	if maxCoords <= 0 || len(termLists) == 0 {
		return nil
	}
	coords := make([]string, 0, maxCoords)
	seen := make(map[string]struct{}, maxCoords)
	for depth := 0; len(coords) < maxCoords; depth++ {
		progressed := false
		for _, list := range termLists {
			if depth >= len(list) {
				continue
			}
			progressed = true
			coord := list[depth]
			if _, dup := seen[coord]; dup {
				continue
			}
			seen[coord] = struct{}{}
			coords = append(coords, coord)
			if len(coords) >= maxCoords {
				break
			}
		}
		if !progressed {
			break
		}
	}
	return coords
}

func (s *Service) trustedSignerPubKeys() []nostr.PubKey {
	if s == nil || s.cfg == nil || len(s.cfg.BrainstormTrustedSigners) == 0 {
		return nil
	}
	out := make([]nostr.PubKey, 0, len(s.cfg.BrainstormTrustedSigners))
	seen := make(map[string]struct{}, len(s.cfg.BrainstormTrustedSigners))
	for _, raw := range s.cfg.BrainstormTrustedSigners {
		hexPK := strings.ToLower(strings.TrimSpace(raw))
		if _, dup := seen[hexPK]; dup {
			continue
		}
		if pk, err := nostr.PubKeyFromHex(hexPK); err == nil {
			seen[hexPK] = struct{}{}
			out = append(out, pk)
		}
	}
	return out
}

func buildNIP85SyncFilter(signers []nostr.PubKey, sinceTS int64) nostr.Filter {
	filter := nostr.Filter{
		Kinds:   []nostr.Kind{domain.KindNIP85UserAssert},
		Authors: signers,
		Limit:   400,
	}
	if sinceTS > 60 {
		filter.Since = nostr.Timestamp(sinceTS - 60)
	}
	return filter
}

func buildSearchSyncFilter(observerHex string, sinceTS int64) nostr.Filter {
	filter := nostr.Filter{
		Kinds: []nostr.Kind{
			domain.KindProductListing,
			domain.KindShippingOption,
			domain.KindEventMarket,
			domain.KindMerchantBooth,
			domain.KindCalendarDate,
			domain.KindCalendarTime,
			domain.KindLabel,
		},
		Limit: 400,
	}
	if sinceTS > 60 {
		filter.Since = nostr.Timestamp(sinceTS - 60)
	}
	if obs := strings.ToLower(strings.TrimSpace(observerHex)); obs != "" {
		filter.Search = "observer:" + obs
	}
	return filter
}

func (s *Service) runSyncPass(ctx context.Context) {
	searchSet := make(map[string]struct{}, len(s.cfg.BrainstormSearchRelays))
	for _, rURL := range s.cfg.BrainstormSearchRelays {
		searchSet[rURL] = struct{}{}
	}

	// 1. NIP-85 WoT assertion sync (plain NIP-01 filter without Search, scoped to trusted signers)
	if signers := s.trustedSignerPubKeys(); len(signers) > 0 {
		seenNIP85 := make(map[string]struct{}, len(s.cfg.BrainstormNIP85Relays))
		for _, rURL := range s.cfg.BrainstormNIP85Relays {
			if _, dup := seenNIP85[rURL]; dup {
				continue
			}
			seenNIP85[rURL] = struct{}{}
			if s.isCircuitOpen(rURL) {
				continue
			}
			_, sharedWithSearch := searchSet[rURL]
			syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := s.syncNIP85Relay(syncCtx, rURL, signers, sharedWithSearch)
			cancel()

			if err != nil {
				s.recordFailure(ctx, rURL, "nip85", err)
				log.Printf("[brainstorm] nip85 sync failed on %s: %v", rURL, err)
			} else {
				s.recordSuccess(ctx, rURL, "nip85")
			}
		}
	}

	// 2. NIP-50 commerce & label sync over Brainstorm search relays
	seenSearch := make(map[string]struct{}, len(s.cfg.BrainstormSearchRelays))
	for _, rURL := range s.cfg.BrainstormSearchRelays {
		if _, dup := seenSearch[rURL]; dup {
			continue
		}
		seenSearch[rURL] = struct{}{}
		if s.isCircuitOpen(rURL) {
			continue
		}

		syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := s.syncSearchRelay(syncCtx, rURL)
		cancel()

		if err != nil {
			s.recordFailure(ctx, rURL, "search", err)
			log.Printf("[brainstorm] search sync failed on %s: %v", rURL, err)
		} else {
			s.recordSuccess(ctx, rURL, "search")
		}
	}
}

const (
	defaultNIP85SyncPageLimit = 400
	maxNIP85SyncPages         = 25
	maxNIP85TiePageLimit      = 4096
)

func (s *Service) effectiveNIP85PageLimit() int {
	if s != nil && s.nip85PageLimit > 0 {
		return s.nip85PageLimit
	}
	return defaultNIP85SyncPageLimit
}

func (s *Service) effectiveNIP85MaxPages() int {
	if s != nil && s.nip85MaxPages > 0 {
		return s.nip85MaxPages
	}
	return maxNIP85SyncPages
}

func (s *Service) effectiveNIP85MaxTieLimit() int {
	if s != nil && s.nip85MaxTieLimit > 0 {
		return s.nip85MaxTieLimit
	}
	return maxNIP85TiePageLimit
}

func (s *Service) effectiveNIP85WriteBudget() time.Duration {
	if s != nil && s.nip85WriteBudget > 0 {
		return s.nip85WriteBudget
	}
	return defaultNIP85WriteBudget
}

var (
	errNIP85CappedWindow         = errors.New("nip85 relay capped an exact-second window that cannot be drained")
	errNIP85WriteBudgetExhausted = errors.New("nip85 write budget exhausted")
)

// persistNIP85Batch persists evs in order under an aggregate write budget that is independent of the fetch
// deadline but still honors caller cancellation. It returns how many leading events were persisted.
func (s *Service) persistNIP85Batch(ctx context.Context, relayURL string, evs []nostr.Event) (int, error) {
	if len(evs) == 0 {
		return 0, nil
	}
	if ctx.Err() == context.Canceled {
		return 0, ctx.Err()
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.effectiveNIP85WriteBudget())
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		if ctx.Err() == context.Canceled {
			cancel()
		}
	})
	defer stop()

	for i, ev := range evs {
		if err := writeCtx.Err(); err != nil {
			if ctx.Err() == context.Canceled {
				return i, ctx.Err()
			}
			return i, fmt.Errorf("%w after %d/%d assertions from %s", errNIP85WriteBudgetExhausted, i, len(evs), relayURL)
		}
		pCtx, pCancel := context.WithTimeout(writeCtx, 5*time.Second)
		err := s.persistRawAndReconcile(pCtx, ev, relayURL)
		pCancel()
		if err != nil && !reconcile.IsPermanentRejection(err) {
			if writeCtx.Err() != nil && ctx.Err() != context.Canceled {
				return i, fmt.Errorf("%w after %d/%d assertions from %s: %v", errNIP85WriteBudgetExhausted, i, len(evs), relayURL, err)
			}
			return i, err
		}
	}
	return len(evs), nil
}

func (s *Service) effectiveNIP85HeadBudget() time.Duration {
	if s != nil && s.nip85HeadBudget > 0 {
		return s.nip85HeadBudget
	}
	return defaultNIP85HeadBudget
}

// ingestNIP85HeadOpportunistic runs a strictly bounded opportunistic head poll (including DB writes)
// during an active backfill without detaching writes past headBudget and skipping already-ingested head IDs.
func (s *Service) ingestNIP85HeadOpportunistic(
	parentCtx context.Context,
	relayURL string,
	signers []nostr.PubKey,
	windowMaxTS int64,
	baseLimit int,
	ingested map[nostr.ID]struct{},
) {
	if windowMaxTS <= 0 || parentCtx.Err() != nil {
		return
	}
	headCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), s.effectiveNIP85HeadBudget())
	defer cancel()

	relay, err := nostr.RelayConnect(headCtx, relayURL, nostr.RelayOptions{})
	if err != nil {
		return
	}
	defer relay.Close()

	headFilter := nostr.Filter{
		Kinds:   []nostr.Kind{domain.KindNIP85UserAssert},
		Authors: signers,
		Since:   nostr.Timestamp(windowMaxTS),
		Limit:   baseLimit,
	}
	sub, err := relay.Subscribe(headCtx, headFilter, nostr.SubscriptionOptions{})
	if err != nil {
		return
	}
	var fresh []nostr.Event
HeadFetch:
	for {
		select {
		case <-parentCtx.Done():
			if parentCtx.Err() == context.Canceled {
				sub.Unsub()
				return
			}
			break HeadFetch
		case <-headCtx.Done():
			break HeadFetch
		case <-sub.EndOfStoredEvents:
			break HeadFetch
		case ev, ok := <-sub.Events:
			if !ok {
				break HeadFetch
			}
			if _, already := ingested[ev.ID]; already {
				continue
			}
			if ev.CheckID() && ev.VerifySignature() {
				fresh = append(fresh, ev)
			}
		}
	}
	sub.Unsub()

	for _, ev := range fresh {
		if headCtx.Err() != nil || parentCtx.Err() == context.Canceled {
			break
		}
		if err := s.persistRawAndReconcile(headCtx, ev, relayURL); err == nil && headCtx.Err() == nil && parentCtx.Err() != context.Canceled {
			if len(ingested) < 8192 {
				ingested[ev.ID] = struct{}{}
			}
		}
	}
}

func (s *Service) loadNIP85Cursor(ctx context.Context, relayURL string, useMemoryCursor bool) int64 {
	if useMemoryCursor {
		s.mu.RLock()
		cur := s.nip85Cursors[relayURL]
		s.mu.RUnlock()
		return cur
	}
	if s.loadCursorFn != nil {
		cCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		cur, err := s.loadCursorFn(cCtx, relayURL)
		cancel()
		if err == nil {
			return cur
		}
		return 0
	}
	if s.db != nil {
		var sinceTS int64
		cCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = s.db.QueryRow(cCtx, `SELECT COALESCE(last_cursor_ts, 0) FROM public.relay_sync_state WHERE relay_url = $1`, relayURL).Scan(&sinceTS)
		cancel()
		return sinceTS
	}
	return 0
}

func (s *Service) commitNIP85Cursor(ctx context.Context, relayURL string, sinceTS, maxTS int64, useMemoryCursor bool) error {
	if useMemoryCursor {
		s.mu.Lock()
		if maxTS > s.nip85Cursors[relayURL] {
			s.nip85Cursors[relayURL] = maxTS
		}
		delete(s.nip85Backfills, relayURL)
		s.mu.Unlock()
		return nil
	}
	if maxTS > sinceTS && (s.db != nil || s.saveCursorFn != nil) {
		if err := s.saveSyncCursor(ctx, relayURL, "nip85", maxTS); err != nil {
			// Retain a completed-window checkpoint so the next pass commits maxTS without replaying the backfill.
			s.mu.Lock()
			if s.nip85Backfills == nil {
				s.nip85Backfills = make(map[string]*nip85BackfillState)
			}
			s.nip85Backfills[relayURL] = &nip85BackfillState{
				windowSinceTS:   sinceTS,
				windowMaxTS:     maxTS,
				completedWindow: true,
			}
			s.mu.Unlock()
			return err
		}
	}
	s.mu.Lock()
	delete(s.nip85Backfills, relayURL)
	s.mu.Unlock()
	return nil
}

type nip85PullProgress struct {
	highestTS    int64
	nextUntil    nostr.Timestamp
	nextLimit    int
	tieTS        int64
	tieAuthorIdx int
	// capLimit is the verified upstream response cap (0 = unknown); pendingShort is the size of a short page
	// whose oldest second is being drained before probing strictly older assertions to verify the cap, and
	// pendingShardMax is the largest exact-second shard seen while that verification is pending.
	capLimit        int
	pendingShort    int
	pendingShardMax int
	complete        bool
}

type nip85PageBoundary struct {
	end  int
	prog nip85PullProgress
}

// nip85FetchedPage is a regular (non-shard) page whose assertions occupy toReconcile[start:end].
type nip85FetchedPage struct {
	start, end int
	until      nostr.Timestamp
}

func (s *Service) syncNIP85Relay(ctx context.Context, relayURL string, signers []nostr.PubKey, useMemoryCursor bool) error {
	sinceTS := s.loadNIP85Cursor(ctx, relayURL, useMemoryCursor)

	baseLimit := s.effectiveNIP85PageLimit()
	maxPages := s.effectiveNIP85MaxPages()
	maxTieLimit := s.effectiveNIP85MaxTieLimit()

	var cp *nip85BackfillState
	var ingestedHead map[nostr.ID]struct{}
	s.mu.RLock()
	if existing := s.nip85Backfills[relayURL]; existing != nil && existing.windowSinceTS == sinceTS {
		cpCopy := *existing
		ingestedHead = make(map[nostr.ID]struct{}, len(existing.ingestedHeadIDs))
		for id := range existing.ingestedHeadIDs {
			ingestedHead[id] = struct{}{}
		}
		cpCopy.ingestedHeadIDs = ingestedHead
		cp = &cpCopy
	}
	s.mu.RUnlock()

	// If a previous pass finished reconciling the entire backfill window and only failed to save the cursor,
	// commit that pending cursor first before running incremental forward sync.
	if cp != nil && cp.completedWindow {
		if err := s.commitNIP85Cursor(ctx, relayURL, sinceTS, cp.windowMaxTS, useMemoryCursor); err != nil {
			return err
		}
		sinceTS = cp.windowMaxTS
		cp = nil
	}

	// Capture the caller's historical deadline budget upfront before any opportunistic head poll
	// so head writes can never consume or cancel the historical backfill's reserved deadline.
	var origHistBudget time.Duration
	if dl, ok := ctx.Deadline(); ok {
		origHistBudget = time.Until(dl)
	}

	startFilter := buildNIP85SyncFilter(signers, sinceTS)
	startFilter.Limit = baseLimit
	windowMaxTS := sinceTS
	initTieTS := int64(0)
	initTieAuthor := 0
	initCapLimit := 0
	var initPending [2]int

	if cp != nil {
		if cp.windowMaxTS > windowMaxTS {
			windowMaxTS = cp.windowMaxTS
		}
		if ingestedHead == nil {
			ingestedHead = make(map[nostr.ID]struct{})
		}
		// While an older backfill checkpoint is active, opportunistically ingest newly published head
		// assertions within an independent bounded budget (including DB writes), while keeping windowMaxTS
		// pinned to the historical window's original high watermark until backfill finishes.
		s.ingestNIP85HeadOpportunistic(ctx, relayURL, signers, windowMaxTS, baseLimit, ingestedHead)

		startFilter.Until = cp.nextUntil
		if cp.nextLimit > 0 {
			startFilter.Limit = cp.nextLimit
		}
		initTieTS = cp.tieTS
		initTieAuthor = cp.tieAuthorIdx
		initCapLimit = cp.capLimit
		initPending = [2]int{cp.pendingShort, cp.pendingShardMax}
	}

	histCtx := ctx
	var histCancel context.CancelFunc
	if cp != nil && origHistBudget > 0 && ctx.Err() != context.Canceled {
		histCtx, histCancel = context.WithTimeout(context.WithoutCancel(ctx), origHistBudget)
		stopProp := context.AfterFunc(ctx, func() {
			if ctx.Err() == context.Canceled {
				histCancel()
			}
		})
		defer stopProp()
		defer histCancel()
	}

	_, prog, err := s.pullNIP85PagesWithShards(histCtx, relayURL, signers, startFilter, baseLimit, windowMaxTS, initTieTS, initTieAuthor, initCapLimit, initPending, maxPages, maxTieLimit)
	if !prog.complete && (prog.nextUntil > 0 || prog.tieTS > 0) {
		s.mu.Lock()
		if s.nip85Backfills == nil {
			s.nip85Backfills = make(map[string]*nip85BackfillState)
		}
		s.nip85Backfills[relayURL] = &nip85BackfillState{
			windowSinceTS:   sinceTS,
			windowMaxTS:     prog.highestTS,
			nextUntil:       prog.nextUntil,
			nextLimit:       prog.nextLimit,
			tieTS:           prog.tieTS,
			tieAuthorIdx:    prog.tieAuthorIdx,
			capLimit:        prog.capLimit,
			pendingShort:    prog.pendingShort,
			pendingShardMax: prog.pendingShardMax,
			ingestedHeadIDs: ingestedHead,
		}
		s.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if prog.complete {
		return s.commitNIP85Cursor(histCtx, relayURL, sinceTS, prog.highestTS, useMemoryCursor)
	}
	return nil
}

func (s *Service) pullNIP85Pages(ctx context.Context, relayURL string, startFilter nostr.Filter, baseLimit int, windowMaxTS int64, maxPages, maxTieLimit int) ([]nostr.Event, int64, nostr.Timestamp, int, bool, error) {
	evs, prog, err := s.pullNIP85PagesWithShards(ctx, relayURL, startFilter.Authors, startFilter, baseLimit, windowMaxTS, 0, 0, 0, [2]int{}, maxPages, maxTieLimit)
	return evs, prog.highestTS, prog.nextUntil, prog.nextLimit, prog.complete, err
}

func (s *Service) pullNIP85PagesWithShards(
	ctx context.Context,
	relayURL string,
	signers []nostr.PubKey,
	startFilter nostr.Filter,
	baseLimit int,
	windowMaxTS int64,
	initTieTS int64,
	initTieAuthor int,
	initCapLimit int,
	initPending [2]int,
	maxPages int,
	maxTieLimit int,
) ([]nostr.Event, nip85PullProgress, error) {
	if baseLimit <= 0 {
		baseLimit = defaultNIP85SyncPageLimit
	}
	if startFilter.Limit <= 0 {
		startFilter.Limit = baseLimit
	}
	if maxPages <= 0 {
		maxPages = maxNIP85SyncPages
	}
	if maxTieLimit < baseLimit {
		maxTieLimit = baseLimit
	}
	if len(signers) == 0 {
		signers = startFilter.Authors
	}

	initProg := nip85PullProgress{
		highestTS:       windowMaxTS,
		nextUntil:       startFilter.Until,
		nextLimit:       startFilter.Limit,
		tieTS:           initTieTS,
		tieAuthorIdx:    initTieAuthor,
		capLimit:        initCapLimit,
		pendingShort:    initPending[0],
		pendingShardMax: initPending[1],
	}

	relay, err := nostr.RelayConnect(ctx, relayURL, nostr.RelayOptions{})
	if err != nil {
		return nil, initProg, err
	}
	defer relay.Close()

	filter := startFilter
	tieTS := initTieTS
	tieAuthorIdx := initTieAuthor
	capLimit := initCapLimit
	pendingShort := initPending[0]
	pendingShardMax := initPending[1]
	seenIDs := make(map[nostr.ID]struct{})
	var toReconcile []nostr.Event
	highestTS := windowMaxTS
	complete := false
	var pullErr error
	progress := func() nip85PullProgress {
		return nip85PullProgress{
			highestTS:       highestTS,
			nextUntil:       filter.Until,
			nextLimit:       filter.Limit,
			tieTS:           tieTS,
			tieAuthorIdx:    tieAuthorIdx,
			capLimit:        capLimit,
			pendingShort:    pendingShort,
			pendingShardMax: pendingShardMax,
			complete:        complete,
		}
	}
	// Progress may only be committed through pages whose assertions were all persisted.
	var boundaries []nip85PageBoundary
	var pages []nip85FetchedPage
	markBoundary := func() {
		boundaries = append(boundaries, nip85PageBoundary{end: len(toReconcile), prog: progress()})
	}

	for page := 0; page < maxPages; page++ {
		if tieTS > 0 {
			if len(signers) == 0 || tieAuthorIdx >= len(signers) {
				prevTie := tieTS
				tieTS = 0
				tieAuthorIdx = 0
				if prevTie <= 1 || (startFilter.Since > 0 && prevTie-1 < int64(startFilter.Since)) {
					complete = true
					break
				}
				filter.Until = nostr.Timestamp(prevTie - 1)
				filter.Limit = baseLimit
				page--
				continue
			}

			// Saturated timestamp shard: drain all assertions for signers[tieAuthorIdx] at exact second tieTS
			// (Limit: 0 omits client limit so all assertions for this author at tieTS stream before EOSE).
			shardFilter := nostr.Filter{
				Kinds:   startFilter.Kinds,
				Authors: []nostr.PubKey{signers[tieAuthorIdx]},
				Since:   nostr.Timestamp(tieTS),
				Until:   nostr.Timestamp(tieTS),
			}
			sub, sErr := relay.Subscribe(ctx, shardFilter, nostr.SubscriptionOptions{})
			if sErr != nil {
				pullErr = sErr
				break
			}
			shardErr := error(nil)
			shardCount := 0
		ShardLoop:
			for {
				select {
				case <-ctx.Done():
					shardErr = ctx.Err()
					break ShardLoop
				case <-sub.EndOfStoredEvents:
					break ShardLoop
				case ev, ok := <-sub.Events:
					if !ok {
						shardErr = fmt.Errorf("relay %s closed before end of stored events", relayURL)
						break ShardLoop
					}
					shardCount++
					ts := int64(ev.CreatedAt)
					if ev.CheckID() && ev.VerifySignature() {
						if ts > highestTS {
							highestTS = ts
						}
						if _, dup := seenIDs[ev.ID]; !dup {
							seenIDs[ev.ID] = struct{}{}
							toReconcile = append(toReconcile, ev)
						}
					}
				}
			}
			sub.Unsub()
			if shardErr != nil {
				pullErr = shardErr
				break
			}
			if pendingShort > 0 && shardCount > pendingShardMax {
				pendingShardMax = shardCount
			}
			if capLimit > 0 && shardCount >= capLimit {
				// The relay's verified cap also truncated this exact-second shard, so it cannot be drained;
				// keep the cursor and checkpoint before this second rather than skipping unread assertions.
				pullErr = fmt.Errorf("%w: relay %s returned %d (cap %d) assertions for signer %s at %d",
					errNIP85CappedWindow, relayURL, shardCount, capLimit, signers[tieAuthorIdx].Hex(), tieTS)
				break
			}
			tieAuthorIdx++
			if tieAuthorIdx >= len(signers) {
				prevTie := tieTS
				tieTS = 0
				tieAuthorIdx = 0
				if prevTie <= 1 || (startFilter.Since > 0 && prevTie-1 < int64(startFilter.Since)) {
					complete = true
					pendingShort, pendingShardMax = 0, 0
					markBoundary()
					break
				}
				filter.Until = nostr.Timestamp(prevTie - 1)
				filter.Limit = baseLimit
			}
			markBoundary()
			continue
		}

		sub, err := relay.Subscribe(ctx, filter, nostr.SubscriptionOptions{})
		if err != nil {
			pullErr = err
			break
		}

		pageStart := len(toReconcile)
		rawCount := 0
		pageMinTS := int64(0)
		pageMaxTS := int64(0)
		haveTS := false
		pageErr := error(nil)

	PageLoop:
		for {
			select {
			case <-ctx.Done():
				pageErr = ctx.Err()
				break PageLoop
			case <-sub.EndOfStoredEvents:
				break PageLoop
			case ev, ok := <-sub.Events:
				if !ok {
					pageErr = fmt.Errorf("relay %s closed before end of stored events", relayURL)
					break PageLoop
				}
				rawCount++
				ts := int64(ev.CreatedAt)
				if !haveTS || ts < pageMinTS {
					pageMinTS = ts
				}
				if !haveTS || ts > pageMaxTS {
					pageMaxTS = ts
				}
				haveTS = true
				if ev.CheckID() && ev.VerifySignature() {
					if ts > highestTS {
						highestTS = ts
					}
					if _, dup := seenIDs[ev.ID]; !dup {
						seenIDs[ev.ID] = struct{}{}
						toReconcile = append(toReconcile, ev)
					}
				}
			}
		}
		sub.Unsub()

		if pageErr != nil {
			pullErr = pageErr
			break
		}
		pages = append(pages, nip85FetchedPage{start: pageStart, end: len(toReconcile), until: filter.Until})

		if pendingShort > 0 {
			// Assertions older than a short page exist, so the relay capped that page below the requested Limit.
			if rawCount > 0 {
				if capLimit == 0 || pendingShort < capLimit {
					capLimit = pendingShort
				}
				if pendingShardMax >= capLimit {
					// Keep the learned cap but resume at the blocked second with a fresh shard scan, so a
					// later pass can drain it once the signer's assertions there fit under the cap.
					blockedTS := int64(filter.Until) + 1
					pullErr = fmt.Errorf("%w: relay %s returned %d (cap %d) assertions for one signer at %d",
						errNIP85CappedWindow, relayURL, pendingShardMax, capLimit, blockedTS)
					tieTS = blockedTS
					tieAuthorIdx = 0
					filter.Until = nostr.Timestamp(blockedTS)
					filter.Limit = baseLimit
					pendingShort, pendingShardMax = 0, 0
					break
				}
			}
			pendingShort, pendingShardMax = 0, 0
		}
		if rawCount == 0 {
			complete = true
			markBoundary()
			break
		}
		if filter.Since > 0 && pageMinTS < int64(filter.Since) {
			complete = true
			markBoundary()
			break
		}
		saturation := filter.Limit
		if capLimit > 0 && capLimit < saturation {
			saturation = capLimit
		}
		if rawCount < saturation {
			if capLimit > 0 {
				// Fewer events than the verified upstream cap before EOSE: the window is drained.
				complete = true
				markBoundary()
				break
			}
			// A short page may be an upstream cap rather than a drained window. Drain its oldest second
			// per signer, then probe strictly older; any older result proves the relay capped this page.
			pendingShort = rawCount
			tieTS = pageMinTS
			tieAuthorIdx = 0
			filter.Until = nostr.Timestamp(pageMinTS)
			markBoundary()
			continue
		}
		if pageMinTS <= 0 {
			markBoundary()
			break
		}

		// Page hit Limit: walk backward cleanly while preserving timestamp ties at pageMinTS.
		if pageMinTS < pageMaxTS {
			filter.Until = nostr.Timestamp(pageMinTS)
			filter.Limit = baseLimit
		} else {
			// Every event in the page shared the exact same CreatedAt timestamp; widen Limit up to maxTieLimit,
			// then partition the saturated second across per-author exact-second shards so sync never stalls.
			if filter.Limit >= maxTieLimit || capLimit > 0 {
				tieTS = pageMinTS
				tieAuthorIdx = 0
				filter.Until = nostr.Timestamp(pageMinTS)
				markBoundary()
				continue
			}
			nextLimit := filter.Limit * 2
			if nextLimit > maxTieLimit {
				nextLimit = maxTieLimit
			}
			filter.Until = nostr.Timestamp(pageMinTS)
			filter.Limit = nextLimit
		}
		markBoundary()
	}

	persisted, writeErr := s.persistNIP85Batch(ctx, relayURL, toReconcile)
	if writeErr == nil {
		return toReconcile, progress(), pullErr
	}

	// Do not advance the forward cursor or skip past unpersisted events: resume from the last fully persisted page.
	prog := initProg
	lastEnd := 0
	advanced := false
	for _, b := range boundaries {
		if b.end > persisted {
			break
		}
		prog = b.prog
		lastEnd = b.end
		advanced = true
	}
	// A regular page covers every assertion in (its oldest timestamp, until], so when only part of it was
	// persisted, resume inclusively at the newest unpersisted timestamp instead of re-saving the whole page.
	if prog.tieTS == 0 {
		for _, pg := range pages {
			if pg.start != lastEnd || persisted <= pg.start || persisted >= pg.end {
				continue
			}
			maxUnpersisted := int64(0)
			for _, ev := range toReconcile[persisted:pg.end] {
				maxUnpersisted = max(maxUnpersisted, int64(ev.CreatedAt))
			}
			if maxUnpersisted <= 0 || (pg.until > 0 && maxUnpersisted >= int64(pg.until)) {
				break
			}
			for _, ev := range toReconcile[pg.start:persisted] {
				prog.highestTS = max(prog.highestTS, int64(ev.CreatedAt))
			}
			prog.nextUntil = nostr.Timestamp(maxUnpersisted)
			prog.complete = false
			advanced = true
			break
		}
	}
	if advanced && errors.Is(writeErr, errNIP85WriteBudgetExhausted) {
		log.Printf("[brainstorm] nip85 sync on %s: %v; resuming from last persisted page", relayURL, writeErr)
		return toReconcile, prog, pullErr
	}
	return toReconcile, prog, writeErr
}

func (s *Service) syncSearchRelay(ctx context.Context, relayURL string) error {
	var sinceTS int64
	if s.db != nil {
		_ = s.db.QueryRow(ctx, `SELECT COALESCE(last_cursor_ts, 0) FROM public.relay_sync_state WHERE relay_url = $1`, relayURL).Scan(&sinceTS)
	}

	maxTS, err := s.pullRelayFilter(ctx, relayURL, buildSearchSyncFilter(s.cfg.ConduitRootObserverPubkey, sinceTS), sinceTS)
	if err != nil {
		return err
	}
	if s.db != nil && maxTS > sinceTS {
		return s.saveSyncCursor(ctx, relayURL, "search", maxTS)
	}
	return nil
}

func (s *Service) saveSyncCursor(ctx context.Context, relayURL, role string, maxTS int64) error {
	cCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if s.saveCursorFn != nil {
		return s.saveCursorFn(cCtx, relayURL, role, maxTS)
	}
	if s.db == nil {
		return nil
	}
	_, err := s.db.Exec(cCtx, `
		INSERT INTO public.relay_sync_state (relay_url, role, last_cursor_ts, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (relay_url) DO UPDATE SET
			last_cursor_ts = GREATEST(public.relay_sync_state.last_cursor_ts, EXCLUDED.last_cursor_ts),
			updated_at = NOW()`, relayURL, role, maxTS)
	return err
}

func (s *Service) pullRelayFilter(ctx context.Context, relayURL string, filter nostr.Filter, sinceTS int64) (int64, error) {
	relay, err := nostr.RelayConnect(ctx, relayURL, nostr.RelayOptions{})
	if err != nil {
		return sinceTS, err
	}
	sub, err := relay.Subscribe(ctx, filter, nostr.SubscriptionOptions{})
	if err != nil {
		relay.Close()
		return sinceTS, err
	}

	var received []nostr.Event
	var pullErr error
PullLoop:
	for {
		select {
		case <-ctx.Done():
			pullErr = ctx.Err()
			break PullLoop
		case <-sub.EndOfStoredEvents:
			break PullLoop
		case ev, ok := <-sub.Events:
			if !ok {
				pullErr = fmt.Errorf("relay %s closed before end of stored events", relayURL)
				break PullLoop
			}
			if ev.CheckID() && ev.VerifySignature() {
				received = append(received, ev)
			}
		}
	}
	sub.Unsub()
	relay.Close()

	maxTS := sinceTS
	for _, ev := range received {
		if int64(ev.CreatedAt) > maxTS {
			maxTS = int64(ev.CreatedAt)
		}
		pCtx, pCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = s.persistRawAndReconcile(pCtx, ev, relayURL)
		pCancel()
	}
	return maxTS, pullErr
}

func (s *Service) isNegWoTCached(subjectHex string) bool {
	s.mu.RLock()
	exp, ok := s.negWoTCache[subjectHex]
	s.mu.RUnlock()
	return ok && time.Now().Before(exp)
}

func (s *Service) markNegWoT(subjectHex string) {
	now := time.Now()
	s.mu.Lock()
	if s.negWoTCache == nil {
		s.negWoTCache = make(map[string]time.Time)
	}
	if len(s.negWoTCache) > 4096 {
		for k, exp := range s.negWoTCache {
			if !now.Before(exp) {
				delete(s.negWoTCache, k)
			}
		}
	}
	s.negWoTCache[subjectHex] = now.Add(negWoTCooldownTTL)
	s.mu.Unlock()
}

func (s *Service) clearNegWoT(subjectHex string) {
	s.mu.Lock()
	delete(s.negWoTCache, subjectHex)
	s.mu.Unlock()
}

func (s *Service) lookupTimeout() time.Duration {
	if s != nil && s.cfg != nil && s.cfg.BrainstormTimeout > 0 {
		return s.cfg.BrainstormTimeout
	}
	return 3 * time.Second
}

type fetchedRelayEvent struct {
	relayURL string
	ev       nostr.Event
}

func (s *Service) fetchNIP85AssertionsAcrossRelays(ctx context.Context, filter nostr.Filter) ([]fetchedRelayEvent, bool) {
	relays := make([]string, 0, len(s.cfg.BrainstormNIP85Relays))
	seenRelays := make(map[string]struct{}, len(s.cfg.BrainstormNIP85Relays))
	for _, rURL := range s.cfg.BrainstormNIP85Relays {
		if _, dup := seenRelays[rURL]; dup {
			continue
		}
		seenRelays[rURL] = struct{}{}
		if s.isCircuitOpen(rURL) {
			continue
		}
		relays = append(relays, rURL)
	}
	if len(relays) == 0 {
		return nil, false
	}

	budgetCtx, budgetCancel := context.WithTimeout(ctx, s.lookupTimeout())
	defer budgetCancel()

	var (
		mu        sync.Mutex
		collected []fetchedRelayEvent
		eoseCount int
		wg        sync.WaitGroup
	)
	for _, rURL := range relays {
		wg.Add(1)
		go func(relayURL string) {
			defer wg.Done()
			relay, err := nostr.RelayConnect(budgetCtx, relayURL, nostr.RelayOptions{})
			if err != nil {
				s.recordFailure(ctx, relayURL, "nip85", err)
				return
			}
			sub, err := relay.Subscribe(budgetCtx, filter, nostr.SubscriptionOptions{})
			if err != nil {
				relay.Close()
				s.recordFailure(ctx, relayURL, "nip85", err)
				return
			}

			var local []fetchedRelayEvent
			relayEOSE := false
		FetchLoop:
			for {
				select {
				case <-budgetCtx.Done():
					break FetchLoop
				case <-sub.EndOfStoredEvents:
					relayEOSE = true
					break FetchLoop
				case ev, ok := <-sub.Events:
					if !ok {
						break FetchLoop
					}
					if ev.CheckID() && ev.VerifySignature() {
						local = append(local, fetchedRelayEvent{relayURL: relayURL, ev: ev})
					}
				}
			}
			sub.Unsub()
			relay.Close()

			if relayEOSE {
				s.recordSuccess(ctx, relayURL, "nip85")
			}

			mu.Lock()
			if relayEOSE {
				eoseCount++
			}
			collected = append(collected, local...)
			mu.Unlock()
		}(rURL)
	}
	wg.Wait()
	return collected, eoseCount == len(relays)
}

func (s *Service) effectiveWoTHydrateChunkSize() int {
	if s != nil && s.wotHydrateChunkSize > 0 {
		return s.wotHydrateChunkSize
	}
	return defaultWoTHydrateChunk
}

func (s *Service) effectiveWoTHydrateMaxPerCall() int {
	if s != nil && s.wotHydrateMaxPerCall > 0 {
		return s.wotHydrateMaxPerCall
	}
	return defaultWoTHydrateMaxBatch
}

func (s *Service) markWoTAttempted(pubkeys []string) {
	now := time.Now()
	s.mu.Lock()
	if s.wotAttemptedAt == nil {
		s.wotAttemptedAt = make(map[string]time.Time)
	}
	if len(s.wotAttemptedAt) > 10000 {
		cutoff := now.Add(-6 * time.Hour)
		for k, ts := range s.wotAttemptedAt {
			if ts.Before(cutoff) {
				delete(s.wotAttemptedAt, k)
			}
		}
	}
	for _, pk := range pubkeys {
		s.wotAttemptedAt[pk] = now
	}
	s.mu.Unlock()
}

func (s *Service) selectMissingWoTBatchFair(candidates []string, missingInDB map[string]struct{}, maxBatch int) []string {
	if maxBatch <= 0 || len(candidates) == 0 || len(missingInDB) == 0 {
		return nil
	}
	type rankedCandidate struct {
		pk       string
		origIdx  int
		lastSeen time.Time
	}
	s.mu.RLock()
	ranked := make([]rankedCandidate, 0, len(missingInDB))
	for idx, pk := range candidates {
		if _, need := missingInDB[pk]; !need {
			continue
		}
		ranked = append(ranked, rankedCandidate{
			pk:       pk,
			origIdx:  idx,
			lastSeen: s.wotAttemptedAt[pk],
		})
	}
	s.mu.RUnlock()

	// Unattempted authors (zero lastSeen) go first, then least-recently-attempted authors,
	// preserving original search rank as tie-breaker so repeated misses never starve later hits.
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.lastSeen.IsZero() != b.lastSeen.IsZero() {
			return a.lastSeen.IsZero()
		}
		if !a.lastSeen.Equal(b.lastSeen) {
			return a.lastSeen.Before(b.lastSeen)
		}
		return a.origIdx < b.origIdx
	})

	limit := minInt(len(ranked), maxBatch)
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, ranked[i].pk)
	}
	return out
}

func selectMissingWoTBatch(candidates []string, missingInDB map[string]struct{}, maxBatch int) []string {
	if maxBatch <= 0 || len(candidates) == 0 || len(missingInDB) == 0 {
		return nil
	}
	out := make([]string, 0, minInt(len(missingInDB), maxBatch))
	for _, pk := range candidates {
		if _, need := missingInDB[pk]; need {
			out = append(out, pk)
			if len(out) >= maxBatch {
				break
			}
		}
	}
	return out
}

// LookupAndReconcileWoT queries configured NIP-85 relays on demand for a subject's kind:30382
// assertion from trusted signers, reconciles all assertions across relays into Postgres,
// and caches negative misses briefly.
func (s *Service) LookupAndReconcileWoT(ctx context.Context, subjectHex string) (float64, bool) {
	if s == nil || s.cfg == nil {
		return 0, false
	}
	subject := strings.ToLower(strings.TrimSpace(subjectHex))
	if !nostr.IsValid32ByteHex(subject) {
		return 0, false
	}
	signers := s.trustedSignerPubKeys()
	if len(signers) == 0 || len(s.cfg.BrainstormNIP85Relays) == 0 {
		return 0, false
	}
	if s.isNegWoTCached(subject) {
		return 0, false
	}

	filter := nostr.Filter{
		Kinds:   []nostr.Kind{domain.KindNIP85UserAssert},
		Authors: signers,
		Tags:    nostr.TagMap{"d": []string{subject}},
		Limit:   len(signers),
	}

	collected, completedEOSE := s.fetchNIP85AssertionsAcrossRelays(ctx, filter)

	var found, persistSucceeded bool
	var bestScore float64
	var bestEventID string
	bestCreatedAt := int64(-1)
	for _, item := range collected {
		a, pErr := domain.ParseWoTAssertion(item.ev, s.cfg.ConduitRootObserverPubkey)
		if pErr != nil || a.SubjectPubkey != subject {
			continue
		}
		if s.db != nil || s.reconciler != nil || s.persistFn != nil {
			pCtx, pCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if s.persistRawAndReconcile(pCtx, item.ev, item.relayURL) == nil {
				persistSucceeded = true
			}
			pCancel()
		}
		evID := item.ev.ID.Hex()
		if !found || a.CreatedAt > bestCreatedAt || (a.CreatedAt == bestCreatedAt && evID < bestEventID) {
			bestScore = a.Score
			bestCreatedAt = a.CreatedAt
			bestEventID = evID
			found = true
		}
	}

	if found {
		s.clearNegWoT(subject)
		if persistSucceeded && s.db != nil {
			var storedScore float64
			if s.db.QueryRow(ctx, `SELECT wot_score FROM public.profiles WHERE pubkey = $1`, subject).Scan(&storedScore) == nil {
				return storedScore, true
			}
		}
		return bestScore, true
	}

	if completedEOSE {
		s.markNegWoT(subject)
	}
	return 0, false
}

func (s *Service) hydrateMissingWoTBatch(ctx context.Context, pubkeys []string) {
	if s == nil || s.cfg == nil || s.db == nil || len(pubkeys) == 0 {
		return
	}
	signers := s.trustedSignerPubKeys()
	if len(signers) == 0 || len(s.cfg.BrainstormNIP85Relays) == 0 {
		return
	}

	candidates := make([]string, 0, len(pubkeys))
	seenCand := make(map[string]struct{}, len(pubkeys))
	for _, raw := range pubkeys {
		pk := strings.ToLower(strings.TrimSpace(raw))
		if _, dup := seenCand[pk]; dup {
			continue
		}
		if nostr.IsValid32ByteHex(pk) && !s.isNegWoTCached(pk) {
			seenCand[pk] = struct{}{}
			candidates = append(candidates, pk)
		}
	}
	if len(candidates) == 0 {
		return
	}

	missingInDB := make(map[string]struct{})
	rows, err := s.db.Query(ctx, `
		SELECT pubkey FROM public.profiles
		WHERE pubkey = ANY($1) AND wot_updated_at IS NULL`, candidates)
	if err != nil {
		return
	}
	for rows.Next() {
		var pk string
		if rows.Scan(&pk) == nil {
			missingInDB[pk] = struct{}{}
		}
	}
	rows.Close()

	s.hydrateMissingWoTAuthors(ctx, candidates, missingInDB, signers)
}

func (s *Service) hydrateMissingWoTAuthors(ctx context.Context, candidates []string, missingInDB map[string]struct{}, signers []nostr.PubKey) []string {
	maxPerCall := s.effectiveWoTHydrateMaxPerCall()
	chunkSize := s.effectiveWoTHydrateChunkSize()
	selected := s.selectMissingWoTBatchFair(candidates, missingInDB, maxPerCall)
	if len(selected) == 0 {
		return nil
	}

	var hydrated []string
	for start := 0; start < len(selected); start += chunkSize {
		if ctx.Err() != nil {
			break
		}
		end := start + chunkSize
		if end > len(selected) {
			end = len(selected)
		}
		chunk := selected[start:end]
		s.markWoTAttempted(chunk)

		chunkSet := make(map[string]struct{}, len(chunk))
		for _, pk := range chunk {
			chunkSet[pk] = struct{}{}
		}
		foundSet := make(map[string]struct{}, len(chunk))

		filter := nostr.Filter{
			Kinds:   []nostr.Kind{domain.KindNIP85UserAssert},
			Authors: signers,
			Tags:    nostr.TagMap{"d": chunk},
			Limit:   len(chunk) * len(signers),
		}

		collected, completedEOSE := s.fetchNIP85AssertionsAcrossRelays(ctx, filter)
		observedOnRelay := make(map[string]struct{}, len(chunk))
		for _, item := range collected {
			a, pErr := domain.ParseWoTAssertion(item.ev, s.cfg.ConduitRootObserverPubkey)
			if pErr != nil {
				continue
			}
			if _, wanted := chunkSet[a.SubjectPubkey]; wanted {
				observedOnRelay[a.SubjectPubkey] = struct{}{}
			}
		}

		interrupted := false
		for _, item := range collected {
			if ctx.Err() != nil {
				interrupted = true
				break
			}
			a, pErr := domain.ParseWoTAssertion(item.ev, s.cfg.ConduitRootObserverPubkey)
			if pErr != nil {
				continue
			}
			if _, wanted := chunkSet[a.SubjectPubkey]; !wanted {
				continue
			}
			pCtx, pCancel := context.WithTimeout(ctx, 3*time.Second)
			saveErr := s.persistRawAndReconcile(pCtx, item.ev, item.relayURL)
			pCancel()
			if saveErr == nil {
				if _, seen := foundSet[a.SubjectPubkey]; !seen {
					foundSet[a.SubjectPubkey] = struct{}{}
					hydrated = append(hydrated, a.SubjectPubkey)
				}
				s.clearNegWoT(a.SubjectPubkey)
			} else if pCtx.Err() != nil || ctx.Err() != nil {
				interrupted = true
			}
		}

		// Only negative-cache confirmed misses from an uninterrupted EOSE lookup where no relay
		// returned a valid assertion for the subject (never poison negWoTCache on save errors/timeouts).
		if completedEOSE && !interrupted && ctx.Err() == nil {
			for _, pk := range chunk {
				if _, seenAssertion := observedOnRelay[pk]; !seenAssertion {
					s.markNegWoT(pk)
				}
			}
		}
	}
	return hydrated
}

// Search executes the 4-tier resilient search pipeline:
// 1. Fresh Supabase Brainstorm Cache -> 2. Live Brainstorm NIP-50 Query -> 3. Stale Brainstorm Cache -> 4. Local Postgres FTS + WoT.
func (s *Service) Search(ctx context.Context, req SearchRequest) (*SearchResult, error) {
	return s.SearchAs(ctx, "", req)
}

// SearchAs accepts a verified caller separately from the cacheable request.
// All access checks happen before fresh cache, live search or fallback.
func (s *Service) SearchAs(ctx context.Context, caller string, req SearchRequest) (*SearchResult, error) {
	if err := req.resolveObserver(s.cfg.ConduitRootObserverPubkey, caller); err != nil {
		return nil, err
	}
	if err := s.authorizeObserver(ctx, caller, req.ObserverPubkey); err != nil {
		return nil, err
	}
	return s.searchResolved(ctx, req)
}

func (s *Service) searchResolved(ctx context.Context, req SearchRequest) (*SearchResult, error) {
	personal := req.ObserverPubkey != "" && req.ObserverPubkey != s.cfg.ConduitRootObserverPubkey
	if req.Limit <= 0 || req.Limit > 100 {
		req.Limit = 30
	}
	if req.MinWoT < 0 {
		req.MinWoT = s.cfg.MinDiscoverWoT
	}
	switch strings.ToLower(strings.TrimSpace(req.Scope)) {
	case "all", "products", "merchants", "events", "category", "ws_nip50":
		req.Scope = strings.ToLower(strings.TrimSpace(req.Scope))
	default:
		req.Scope = "all"
	}

	qHash := HashSearchQuery(req)

	// Tier 1: Fresh Cache
	if cached, ok := s.loadCache(ctx, qHash, false); ok && cached.ObserverPubkey == req.ObserverPubkey {
		cached.Source = "cache_fresh"
		return cached, nil
	}

	// Tier 2: Live Brainstorm NIP-50 Query (skipped if circuits are open)
	liveEvents, relayURL, liveErr := s.queryBrainstormLive(ctx, req)
	if liveErr == nil && len(liveEvents) > 0 {
		res := s.saveCacheAndBuildResult(ctx, qHash, req, liveEvents, relayURL)
		res.Source = "brainstorm_live"
		return res, nil
	}

	// An EOSE without hits cannot tell us whether scores exist. Do not
	// substitute a different perspective or resurrect stale matches.
	if personal && errors.Is(liveErr, errEmptySearch) {
		return &SearchResult{Source: "brainstorm_empty", ObserverPubkey: req.ObserverPubkey}, nil
	}

	// Tier 3: Stale Brainstorm Cache (if Brainstorm relay is down or disappears)
	if stale, ok := s.loadCache(ctx, qHash, true); ok && stale.ObserverPubkey == req.ObserverPubkey {
		stale.Source = "cache_stale_fallback"
		return stale, nil
	}

	// Tier 4: Local Supabase PostgreSQL Full-Text Search + Cached WoT Ranking
	// NIP-50 sends bare events and cannot disclose a change of perspective.
	if personal && req.Scope == "ws_nip50" {
		return nil, fmt.Errorf("personal observer unavailable: %w", liveErr)
	}
	requested := req.ObserverPubkey
	req.ObserverPubkey = s.cfg.ConduitRootObserverPubkey
	localRes, err := s.localPostgresFallback(ctx, req)
	if err != nil {
		return nil, err
	}
	localRes.Source = "postgres_local_fallback"
	if personal {
		localRes.RequestedObserverPubkey = requested
		localRes.ObserverFallback = true
	}
	return localRes, nil
}

var errEmptySearch = errors.New("upstream completed search without matches")

func (s *Service) queryBrainstormLive(ctx context.Context, req SearchRequest) ([]nostr.Event, string, error) {
	kinds := []nostr.Kind{domain.KindProductListing, domain.KindProfile}
	switch req.Scope {
	case "products", "category":
		kinds = []nostr.Kind{domain.KindProductListing}
	case "merchants":
		kinds = []nostr.Kind{domain.KindProfile}
	case "events":
		kinds = []nostr.Kind{domain.KindEventMarket, domain.KindCalendarTime, domain.KindCalendarDate}
	}

	nip50Search := BuildBrainstormNIP50Query(req.Query, req.ObserverPubkey)
	filter := nostr.Filter{
		Kinds:  kinds,
		Search: nip50Search,
		Limit:  req.Limit,
	}
	if req.MerchantPubkey != "" {
		if pk, err := nostr.PubKeyFromHex(req.MerchantPubkey); err == nil {
			filter.Authors = []nostr.PubKey{pk}
		}
	}
	if req.Category != "" {
		filter.Tags = nostr.TagMap{"t": []string{strings.ToLower(req.Category)}}
	}

	empty := false
	for _, rURL := range s.cfg.BrainstormSearchRelays {
		if s.isCircuitOpen(rURL) {
			continue
		}

		qCtx, cancel := context.WithTimeout(ctx, s.cfg.BrainstormTimeout)
		relay, err := nostr.RelayConnect(qCtx, rURL, nostr.RelayOptions{})
		if err != nil {
			cancel()
			s.recordFailure(ctx, rURL, "search", err)
			continue
		}

		sub, err := relay.Subscribe(qCtx, filter, nostr.SubscriptionOptions{})
		if err != nil {
			relay.Close()
			cancel()
			s.recordFailure(ctx, rURL, "search", err)
			continue
		}

		var out []nostr.Event
		gotEOSE := false
	CollectLoop:
		for {
			select {
			case <-qCtx.Done():
				break CollectLoop
			case <-sub.EndOfStoredEvents:
				gotEOSE = true
				break CollectLoop
			case ev, ok := <-sub.Events:
				if !ok {
					break CollectLoop
				}
				if ev.CheckID() && ev.VerifySignature() {
					out = append(out, ev)
				}
			}
		}
		sub.Unsub()
		relay.Close()
		cancel()

		// Hydrate missing Conduit WoT scores for product listing authors before
		// checkListingQuota runs so ungranted WoT-eligible merchants are not
		// falsely rejected on their first live search hit.
		if s.db != nil && ctx.Err() == nil {
			var listingAuthors []string
			for _, ev := range out {
				if ev.Kind == domain.KindProductListing {
					listingAuthors = appendUnique(listingAuthors, ev.PubKey.Hex())
				}
			}
			if len(listingAuthors) > 0 {
				budget := 2 * time.Second
				if deadline, ok := ctx.Deadline(); ok {
					rem := time.Until(deadline)
					if rem <= 1500*time.Millisecond {
						budget = 0
					} else if half := rem / 2; half < budget {
						budget = half
					}
				}
				if budget > 0 {
					hCtx, hCancel := context.WithTimeout(ctx, budget)
					s.hydrateMissingWoTBatch(hCtx, listingAuthors)
					hCancel()
				}
			}
		}

		// Rejected listing and market imports must not reappear in live search or cached results.
		accepted := out[:0]
		for _, ev := range out {
			if ctx.Err() != nil {
				break
			}
			pCtx, pCancel := context.WithTimeout(ctx, 3*time.Second)
			err := s.persistRawAndReconcile(pCtx, ev, rURL)
			pCancel()
			if (ev.Kind == domain.KindProductListing || ev.Kind == domain.KindEventMarket) && err != nil {
				continue
			}
			accepted = append(accepted, ev)
		}
		out = accepted

		s.recordSuccess(ctx, rURL, "search")
		if len(out) > 0 {
			return out, rURL, nil
		}
		if gotEOSE {
			empty = true
		}
	}
	if empty {
		return nil, "", errEmptySearch
	}
	return nil, "", fmt.Errorf("no reachable brainstorm search relay returned hits")
}

func (s *Service) persistRawAndReconcile(ctx context.Context, ev nostr.Event, originRelay string) error {
	if s != nil && s.persistFn != nil {
		return s.persistFn(ctx, ev, originRelay)
	}
	return reconcile.SaveRawAndReconcile(ctx, s.db, s.reconciler, ev, originRelay)
}

func (s *Service) saveCacheAndBuildResult(ctx context.Context, qHash string, req SearchRequest, events []nostr.Event, sourceRelay string) *SearchResult {
	var ids, coords, pubkeys []string
	wotFiltered := !strings.Contains(strings.ToLower(req.Query), "include:spam")

	for _, ev := range events {
		ids = append(ids, ev.ID.Hex())
		pkHex := ev.PubKey.Hex()
		pubkeys = appendUnique(pubkeys, pkHex)
		if ev.Kind >= 30000 && ev.Kind < 40000 {
			d, _ := domain.ExtractIndexedTagValues(ev.Tags)
			coords = appendUnique(coords, fmt.Sprintf("%d:%s:%s", ev.Kind, pkHex, d))
		}
	}

	if s.db != nil && ctx.Err() == nil && wotFiltered && req.ObserverPubkey == s.cfg.ConduitRootObserverPubkey {
		s.hydrateMissingWoTBatch(ctx, pubkeys)
		// When Brainstorm's observer:<ROOT> sort:rank search returns hits, membership in the
		// result proves the author is inside the observer's Web of Trust even before their
		// explicit kind:30382 assertion arrives. Seed a conservative rank-ordered floor until 30382 syncs.
		for idx, ev := range events {
			if ctx.Err() != nil {
				break
			}
			derivedScore := 0.35 - float64(minInt(idx, 25))*0.01
			_, _ = s.db.Exec(ctx, `
				UPDATE public.profiles
				SET wot_score = GREATEST(wot_score, $2),
				    wot_source_relay = COALESCE(wot_source_relay, $3)
				WHERE pubkey = $1 AND wot_updated_at IS NULL`,
				ev.PubKey.Hex(), derivedScore, sourceRelay)
		}
	}

	if s.db != nil {
		filterJSON := marshalJSONStr(req)
		freshSec := int(s.cfg.BrainstormCacheTTL.Seconds())
		staleSec := int(s.cfg.BrainstormStaleTTL.Seconds())
		_, _ = s.db.Exec(ctx, `
			INSERT INTO public.brainstorm_search_cache (
				query_hash, scope, observer_pubkey, raw_query, filter_json,
				matched_event_ids, matched_coordinates, matched_pubkeys, source_relay,
				fetched_at, expires_at, stale_until
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9,
				NOW(), NOW() + ($10 || ' seconds')::interval, NOW() + ($11 || ' seconds')::interval
			)
			ON CONFLICT (query_hash) DO UPDATE SET
				matched_event_ids = EXCLUDED.matched_event_ids,
				matched_coordinates = EXCLUDED.matched_coordinates,
				matched_pubkeys = EXCLUDED.matched_pubkeys,
				source_relay = EXCLUDED.source_relay,
				fetched_at = NOW(),
				expires_at = EXCLUDED.expires_at,
				stale_until = EXCLUDED.stale_until`,
			qHash, req.Scope, req.ObserverPubkey, req.Query, filterJSON,
			nonNilSlice(ids), nonNilSlice(coords), nonNilSlice(pubkeys), sourceRelay,
			fmt.Sprintf("%d", freshSec), fmt.Sprintf("%d", staleSec),
		)
	}

	return &SearchResult{
		ObserverPubkey: req.ObserverPubkey,
		EventIDs:       ids,
		Coordinates:    coords,
		MatchedPubkeys: pubkeys,
		RawEvents:      events,
	}
}

func (s *Service) loadCache(ctx context.Context, qHash string, allowStale bool) (*SearchResult, bool) {
	if s.db == nil {
		return nil, false
	}
	cond := "expires_at > NOW()"
	if allowStale {
		cond = "stale_until > NOW()"
	}

	var observer string
	var ids, coords, pks []string
	err := s.db.QueryRow(ctx, `
		SELECT observer_pubkey, matched_event_ids, matched_coordinates, matched_pubkeys
		FROM public.brainstorm_search_cache
		WHERE query_hash = $1 AND `+cond, qHash).Scan(&observer, &ids, &coords, &pks)
	if err != nil || (len(ids) == 0 && len(pks) == 0) {
		return nil, false
	}

	var events []nostr.Event
	if len(ids) > 0 {
		rows, qErr := s.db.Query(ctx, `
			SELECT id, pubkey, created_at, kind, tags, content, sig
			FROM public.nostr_events
			WHERE id = ANY($1)
			ORDER BY array_position($1::text[], id)`, ids)
		if qErr == nil {
			for rows.Next() {
				if ev, ok := scanStoredEvent(rows); ok {
					events = append(events, ev)
				}
			}
			rows.Close()
		}
	}

	return &SearchResult{
		ObserverPubkey: observer,
		EventIDs:       ids,
		Coordinates:    coords,
		MatchedPubkeys: pks,
		RawEvents:      events,
	}, true
}

func (s *Service) localPostgresFallback(ctx context.Context, req SearchRequest) (*SearchResult, error) {
	if s.db == nil {
		return &SearchResult{ObserverPubkey: req.ObserverPubkey}, nil
	}

	res := &SearchResult{ObserverPubkey: req.ObserverPubkey}
	q := security.SanitizeSearchQuery(req.Query, 256)
	qLike := security.EscapeILIKE(q)

	if req.Scope == "all" || req.Scope == "products" || req.Scope == "category" {
		prodFormat := strings.ToLower(strings.TrimSpace(req.ProductFormat))
		if prodFormat != "digital" && prodFormat != "physical" {
			prodFormat = ""
		}
		rows, err := s.db.Query(ctx, `
			SELECT ml.coordinate, ml.event_id, ml.pubkey, ml.raw_event
			FROM public.marketplace_listings ml
			JOIN public.profiles p ON p.pubkey = ml.pubkey
			WHERE `+db.EligibleListingWhereSQL("$1", "$5")+`
			  AND ($2 = '' OR ml.search_tsv @@ websearch_to_tsquery('english', $2) OR ml.title ILIKE '%' || $7 || '%' ESCAPE '\')
			  AND ($3 = '' OR $3 = ANY(ml.categories))
			  AND ($4 = '' OR ml.pubkey = $4)
			  AND ($8 = '' OR ml.product_format = $8)
			ORDER BY
			  (p.merchant_shopping_ready AND ml.product_shopping_ready) DESC,
			  (p.wot_score * 0.45 + ml.readiness_score * 0.35 +
			   CASE WHEN $2 <> '' THEN ts_rank(ml.search_tsv, websearch_to_tsquery('english', $2)) * 0.20 ELSE 0.10 END) DESC,
			  ml.event_created_at DESC
			LIMIT $6`,
			req.MinWoT, q, strings.ToLower(req.Category), req.MerchantPubkey, strings.ToUpper(req.Country), req.Limit, qLike, prodFormat)
		if err == nil {
			for rows.Next() {
				var coord, evID, pk string
				var raw []byte
				if rows.Scan(&coord, &evID, &pk, &raw) == nil {
					res.Coordinates = append(res.Coordinates, coord)
					res.EventIDs = append(res.EventIDs, evID)
					res.MatchedPubkeys = appendUnique(res.MatchedPubkeys, pk)
					var ev nostr.Event
					if json.Unmarshal(raw, &ev) == nil {
						res.RawEvents = append(res.RawEvents, ev)
					}
				}
			}
			rows.Close()
		}
	}

	if req.Scope == "all" || req.Scope == "merchants" {
		rows, err := s.db.Query(ctx, `
			SELECT p.pubkey, p.raw_kind0_event
			FROM public.profiles p
			WHERE p.policy_status = 'allowed'
			  AND p.wot_score >= $1
			  AND ($2 = '' OR p.search_tsv @@ websearch_to_tsquery('english', $2) OR p.display_name ILIKE '%' || $4 || '%' ESCAPE '\' OR p.name ILIKE '%' || $4 || '%' ESCAPE '\')
			  AND `+db.EligibleMerchantCountrySQL("$5")+`
			ORDER BY p.merchant_shopping_ready DESC, p.wot_score DESC, p.readiness_score DESC
			LIMIT $3`, req.MinWoT, q, req.Limit, qLike, strings.ToUpper(req.Country))
		if err == nil {
			for rows.Next() {
				var pk string
				var raw []byte
				if rows.Scan(&pk, &raw) == nil {
					res.MatchedPubkeys = appendUnique(res.MatchedPubkeys, pk)
					if len(raw) > 0 {
						var ev nostr.Event
						if json.Unmarshal(raw, &ev) == nil {
							res.RawEvents = append(res.RawEvents, ev)
						}
					}
				}
			}
			rows.Close()
		}
	}

	return res, nil
}

// RelayTagToBrainstorm forwards a signed NIP-32 kind:1985 label created in Conduit to Brainstorm tag relays.
func (s *Service) RelayTagToBrainstorm(ctx context.Context, ev nostr.Event) bool {
	if ev.Kind != domain.KindLabel {
		return false
	}
	var delivered bool
	for _, rURL := range s.cfg.BrainstormTagRelays {
		pubCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		relay, err := nostr.RelayConnect(pubCtx, rURL, nostr.RelayOptions{})
		if err == nil {
			if relay.Publish(pubCtx, ev) == nil {
				delivered = true
			}
			relay.Close()
		}
		cancel()
	}
	if delivered && s.db != nil {
		_, _ = s.db.Exec(ctx, `UPDATE public.entity_tags SET relayed_to_brainstorm = TRUE WHERE event_id = $1`, ev.ID.Hex())
	}
	return delivered
}

func (s *Service) RelayHealthSummary() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var allRelays []string
	if s.cfg != nil {
		for _, r := range append(append([]string{}, s.cfg.BrainstormSearchRelays...), append(s.cfg.BrainstormNIP85Relays, s.cfg.BrainstormTagRelays...)...) {
			allRelays = appendUnique(allRelays, r)
		}
	}
	out := make(map[string]any, len(allRelays))
	now := time.Now()
	for _, r := range allRelays {
		h, ok := s.breaker[r]
		if !ok {
			out[r] = map[string]any{"healthy": true, "consecutive_failures": 0}
			continue
		}
		out[r] = map[string]any{
			"healthy":              now.After(h.openUntil),
			"consecutive_failures": h.failures,
			"circuit_open_until":   h.openUntil,
		}
	}
	return out
}

func (s *Service) isCircuitOpen(relayURL string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.breaker[relayURL]
	return ok && time.Now().Before(h.openUntil)
}

func (s *Service) recordSuccess(ctx context.Context, relayURL, role string) {
	s.mu.Lock()
	s.breaker[relayURL] = &relayHealth{failures: 0}
	s.mu.Unlock()

	if s.db != nil {
		_, _ = s.db.Exec(ctx, `
			INSERT INTO public.relay_sync_state (relay_url, role, last_synced_at, is_healthy, circuit_open_until, consecutive_failures, updated_at)
			VALUES ($1, $2, NOW(), TRUE, NULL, 0, NOW())
			ON CONFLICT (relay_url) DO UPDATE SET
				last_synced_at = NOW(), is_healthy = TRUE, circuit_open_until = NULL, consecutive_failures = 0, updated_at = NOW()`,
			relayURL, role)
	}
}

func (s *Service) recordFailure(ctx context.Context, relayURL, role string, err error) {
	s.mu.Lock()
	h, ok := s.breaker[relayURL]
	if !ok {
		h = &relayHealth{}
		s.breaker[relayURL] = h
	}
	h.failures++
	var openUntil *time.Time
	if h.failures >= 3 {
		backoff := time.Duration(minInt(h.failures, 10)*15) * time.Second
		t := time.Now().Add(backoff)
		h.openUntil = t
		openUntil = &t
	}
	failures := h.failures
	s.mu.Unlock()

	if s.db != nil {
		_, _ = s.db.Exec(ctx, `
			INSERT INTO public.relay_sync_state (relay_url, role, is_healthy, circuit_open_until, consecutive_failures, last_error, updated_at)
			VALUES ($1, $2, FALSE, $3, $4, $5, NOW())
			ON CONFLICT (relay_url) DO UPDATE SET
				is_healthy = FALSE, circuit_open_until = $3, consecutive_failures = $4, last_error = $5, updated_at = NOW()`,
			relayURL, role, openUntil, failures, err.Error())
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanStoredEvent(row rowScanner) (nostr.Event, bool) {
	var idHex, pkHex, content, sigHex string
	var createdAt int64
	var kind int
	var tagsJSON []byte
	if err := row.Scan(&idHex, &pkHex, &createdAt, &kind, &tagsJSON, &content, &sigHex); err != nil {
		return nostr.Event{}, false
	}
	id, err1 := nostr.IDFromHex(idHex)
	pk, err2 := nostr.PubKeyFromHex(pkHex)
	sigBytes, err3 := nostr.HexDecodeString(sigHex)
	if err1 != nil || err2 != nil || err3 != nil || len(sigBytes) != 64 {
		return nostr.Event{}, false
	}
	var tags nostr.Tags
	_ = json.Unmarshal(tagsJSON, &tags)
	var sig [64]byte
	copy(sig[:], sigBytes)
	return nostr.Event{
		ID:        id,
		PubKey:    pk,
		CreatedAt: nostr.Timestamp(createdAt),
		Kind:      nostr.Kind(kind),
		Tags:      tags,
		Content:   content,
		Sig:       sig,
	}, true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func appendUnique(slice []string, val string) []string {
	for _, existing := range slice {
		if existing == val {
			return slice
		}
	}
	return append(slice, val)
}

func marshalJSONStr(v any) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}
