package brainstorm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"github.com/conduit-market/newrelay/internal/config"
	"github.com/conduit-market/newrelay/internal/domain"
	"github.com/conduit-market/newrelay/internal/security"
	"github.com/jackc/pgx/v5/pgconn"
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
	Source         string        `json:"source"` // "cache_fresh", "brainstorm_live", "cache_stale_fallback", "postgres_local_fallback"
	ObserverPubkey string        `json:"observer_pubkey"`
	EventIDs       []string      `json:"event_ids,omitempty"`
	Coordinates    []string      `json:"coordinates,omitempty"`
	MatchedPubkeys []string      `json:"matched_pubkeys,omitempty"`
	RawEvents      []nostr.Event `json:"raw_events,omitempty"`
}

type relayHealth struct {
	failures  int
	openUntil time.Time
}

type Service struct {
	cfg        *config.Config
	db         *pgxpool.Pool
	reconciler *Reconciler
	mu         sync.RWMutex
	breaker    map[string]*relayHealth
}

func NewService(cfg *config.Config, db *pgxpool.Pool, reconciler *Reconciler) *Service {
	return &Service{
		cfg:        cfg,
		db:         db,
		reconciler: reconciler,
		breaker:    make(map[string]*relayHealth),
	}
}

func (s *Service) Reconciler() *Reconciler { return s.reconciler }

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
		res, err := s.Search(ctx, SearchRequest{
			Scope:          "category",
			Query:          c.q,
			ObserverPubkey: s.cfg.ConduitRootObserverPubkey,
			MinWoT:         s.cfg.MinDiscoverWoT,
			Limit:          60,
		})
		if err == nil && len(res.Coordinates) > 0 {
			_, _ = s.db.Exec(ctx, `
				UPDATE public.category_feeds
				SET cached_listing_coordinates = $2, last_preloaded_at = NOW(), updated_at = NOW()
				WHERE slug = $1`, c.slug, res.Coordinates)
		}
	}
}

func (s *Service) runSyncPass(ctx context.Context) {
	seen := make(map[string]struct{})
	allRelays := append([]string{}, s.cfg.BrainstormNIP85Relays...)
	allRelays = append(allRelays, s.cfg.BrainstormSearchRelays...)

	for _, rURL := range allRelays {
		if _, dup := seen[rURL]; dup {
			continue
		}
		seen[rURL] = struct{}{}
		if s.isCircuitOpen(rURL) {
			continue
		}

		syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := s.syncSingleRelay(syncCtx, rURL)
		cancel()

		if err != nil {
			s.recordFailure(ctx, rURL, "sync", err)
			log.Printf("[brainstorm] sync failed on %s: %v", rURL, err)
		} else {
			s.recordSuccess(ctx, rURL, "sync")
		}
	}
}

func (s *Service) syncSingleRelay(ctx context.Context, relayURL string) error {
	var sinceTS int64
	if s.db != nil {
		_ = s.db.QueryRow(ctx, `SELECT COALESCE(last_cursor_ts, 0) FROM public.relay_sync_state WHERE relay_url = $1`, relayURL).Scan(&sinceTS)
	}

	relay, err := nostr.RelayConnect(ctx, relayURL, nostr.RelayOptions{})
	if err != nil {
		return err
	}
	defer relay.Close()

	filter := nostr.Filter{
		Kinds: []nostr.Kind{
			domain.KindNIP85UserAssert,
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
	if s.cfg.ConduitRootObserverPubkey != "" {
		filter.Search = "observer:" + s.cfg.ConduitRootObserverPubkey
	}

	sub, err := relay.Subscribe(ctx, filter, nostr.SubscriptionOptions{})
	if err != nil {
		return err
	}
	defer sub.Unsub()

	maxTS := sinceTS
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sub.EndOfStoredEvents:
			if s.db != nil && maxTS > sinceTS {
				_, _ = s.db.Exec(ctx, `
					INSERT INTO public.relay_sync_state (relay_url, role, last_cursor_ts, updated_at)
					VALUES ($1, 'sync', $2, NOW())
					ON CONFLICT (relay_url) DO UPDATE SET
						last_cursor_ts = GREATEST(public.relay_sync_state.last_cursor_ts, EXCLUDED.last_cursor_ts),
						updated_at = NOW()`, relayURL, maxTS)
			}
			return nil
		case ev, ok := <-sub.Events:
			if !ok {
				return nil
			}
			if !ev.CheckID() || !ev.VerifySignature() {
				continue
			}
			if int64(ev.CreatedAt) > maxTS {
				maxTS = int64(ev.CreatedAt)
			}
			pCtx, pCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = s.persistRawAndReconcile(pCtx, ev, relayURL)
			pCancel()
		}
	}
}

// Search executes the 4-tier resilient search pipeline:
// 1. Fresh Supabase Brainstorm Cache -> 2. Live Brainstorm NIP-50 Query -> 3. Stale Brainstorm Cache -> 4. Local Postgres FTS + WoT.
func (s *Service) Search(ctx context.Context, req SearchRequest) (*SearchResult, error) {
	if req.ObserverPubkey == "" {
		req.ObserverPubkey = s.cfg.ConduitRootObserverPubkey
	}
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
	if cached, ok := s.loadCache(ctx, qHash, false); ok {
		cached.Source = "cache_fresh"
		return cached, nil
	}

	// Tier 2: Live Brainstorm NIP-50 Query (skipped if circuits are open)
	if liveEvents, relayURL, err := s.queryBrainstormLive(ctx, req); err == nil && len(liveEvents) > 0 {
		res := s.saveCacheAndBuildResult(ctx, qHash, req, liveEvents, relayURL)
		res.Source = "brainstorm_live"
		return res, nil
	}

	// Tier 3: Stale Brainstorm Cache (if Brainstorm relay is down or disappears)
	if stale, ok := s.loadCache(ctx, qHash, true); ok {
		stale.Source = "cache_stale_fallback"
		return stale, nil
	}

	// Tier 4: Local Supabase PostgreSQL Full-Text Search + Cached WoT Ranking
	localRes, err := s.localPostgresFallback(ctx, req)
	if err != nil {
		return nil, err
	}
	localRes.Source = "postgres_local_fallback"
	return localRes, nil
}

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
	CollectLoop:
		for {
			select {
			case <-qCtx.Done():
				break CollectLoop
			case <-sub.EndOfStoredEvents:
				break CollectLoop
			case ev, ok := <-sub.Events:
				if !ok {
					break CollectLoop
				}
				if ev.CheckID() && ev.VerifySignature() {
					out = append(out, ev)
					pCtx, pCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					_ = s.persistRawAndReconcile(pCtx, ev, rURL)
					pCancel()
				}
			}
		}
		sub.Unsub()
		relay.Close()
		cancel()

		s.recordSuccess(ctx, rURL, "search")
		if len(out) > 0 {
			return out, rURL, nil
		}
	}
	return nil, "", fmt.Errorf("no reachable brainstorm search relay returned hits")
}

func (s *Service) persistRawAndReconcile(ctx context.Context, ev nostr.Event, originRelay string) error {
	if s.reconciler != nil {
		if ev.Kind == domain.KindNIP85UserAssert && !s.reconciler.IsTrustedAssertionSigner(ev) {
			return fmt.Errorf("untrusted NIP-85 assertion signer %s", ev.PubKey.Hex())
		}
		if s.reconciler.IsEventTombstoned(ctx, ev) {
			return nil
		}
	}

	if s.db != nil {
		dTag, tagVals := domain.ExtractIndexedTagValues(ev.Tags)
		tagsJSON := marshalJSONStr(ev.Tags)
		sigHex := nostr.HexEncodeToString(ev.Sig[:])

		var cmdTag pgconn.CommandTag
		var dbErr error
		if ev.Kind >= 30000 && ev.Kind < 40000 {
			cmdTag, dbErr = s.db.Exec(ctx, `
				INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (kind, pubkey, d_tag) WHERE (kind >= 30000 AND kind < 40000)
				DO UPDATE SET id = EXCLUDED.id, created_at = EXCLUDED.created_at, tags = EXCLUDED.tags,
				              tag_values = EXCLUDED.tag_values, content = EXCLUDED.content, sig = EXCLUDED.sig, origin_relay = EXCLUDED.origin_relay
				WHERE EXCLUDED.created_at > public.nostr_events.created_at
				   OR (EXCLUDED.created_at = public.nostr_events.created_at AND EXCLUDED.id < public.nostr_events.id)`,
				ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), dTag, tagsJSON, nonNilSlice(tagVals), ev.Content, sigHex, originRelay)
		} else if ev.Kind == 0 || ev.Kind == 3 || (ev.Kind >= 10000 && ev.Kind < 20000) {
			cmdTag, dbErr = s.db.Exec(ctx, `
				INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
				VALUES ($1, $2, $3, $4, '', $5, $6, $7, $8, $9)
				ON CONFLICT (kind, pubkey) WHERE (kind IN (0, 3) OR (kind >= 10000 AND kind < 20000))
				DO UPDATE SET id = EXCLUDED.id, created_at = EXCLUDED.created_at, tags = EXCLUDED.tags,
				              tag_values = EXCLUDED.tag_values, content = EXCLUDED.content, sig = EXCLUDED.sig, origin_relay = EXCLUDED.origin_relay
				WHERE EXCLUDED.created_at > public.nostr_events.created_at
				   OR (EXCLUDED.created_at = public.nostr_events.created_at AND EXCLUDED.id < public.nostr_events.id)`,
				ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), tagsJSON, nonNilSlice(tagVals), ev.Content, sigHex, originRelay)
		} else {
			cmdTag, dbErr = s.db.Exec(ctx, `
				INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (id) DO NOTHING`,
				ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), dTag, tagsJSON, nonNilSlice(tagVals), ev.Content, sigHex, originRelay)
		}
		if dbErr != nil {
			return dbErr
		}
		if cmdTag.RowsAffected() == 0 && ev.Kind != domain.KindDeletion {
			if !s.isCurrentStoredWinner(ctx, ev, dTag) {
				return nil
			}
		}
	}
	if s.reconciler != nil {
		return s.reconciler.IngestEvent(ctx, ev, originRelay)
	}
	return nil
}

// isCurrentStoredWinner determines whether an unchanged raw `nostr_events` write (`RowsAffected() == 0`)
// should still run idempotent domain reconciliation — repairing any unfinished projection from an
// earlier interrupted attempt while still blocking stale older revisions and non-idempotent counter replays.
func (s *Service) isCurrentStoredWinner(ctx context.Context, ev nostr.Event, dTag string) bool {
	if s.db == nil {
		return false
	}
	switch {
	case ev.Kind >= 30000 && ev.Kind < 40000:
		var storedID string
		err := s.db.QueryRow(ctx, `
			SELECT id FROM public.nostr_events
			WHERE kind = $1 AND pubkey = $2 AND d_tag = $3`,
			int(ev.Kind), ev.PubKey.Hex(), dTag).Scan(&storedID)
		return err == nil && storedID == ev.ID.Hex()
	case ev.Kind == 0 || ev.Kind == 3 || (ev.Kind >= 10000 && ev.Kind < 20000):
		var storedID string
		err := s.db.QueryRow(ctx, `
			SELECT id FROM public.nostr_events
			WHERE kind = $1 AND pubkey = $2`,
			int(ev.Kind), ev.PubKey.Hex()).Scan(&storedID)
		return err == nil && storedID == ev.ID.Hex()
	case ev.Kind == domain.KindLabel:
		return true
	default:
		// Reactions, comments, and zaps increment aggregate counters in `social_signals` and must not replay
		return false
	}
}

func (s *Service) saveCacheAndBuildResult(ctx context.Context, qHash string, req SearchRequest, events []nostr.Event, sourceRelay string) *SearchResult {
	var ids, coords, pubkeys []string
	wotFiltered := !strings.Contains(strings.ToLower(req.Query), "include:spam")

	for idx, ev := range events {
		ids = append(ids, ev.ID.Hex())
		pkHex := ev.PubKey.Hex()
		pubkeys = appendUnique(pubkeys, pkHex)
		if ev.Kind >= 30000 && ev.Kind < 40000 {
			d, _ := domain.ExtractIndexedTagValues(ev.Tags)
			coords = appendUnique(coords, fmt.Sprintf("%d:%s:%s", ev.Kind, pkHex, d))
		}
		// When Brainstorm's observer:<ROOT> sort:rank search returns hits, membership in the
		// result proves the author is inside the observer's Web of Trust even before their
		// explicit kind:30382 assertion arrives. Seed a conservative rank-ordered floor until 30382 syncs.
		if s.db != nil && wotFiltered && (s.cfg.ConduitRootObserverPubkey == "" || req.ObserverPubkey == s.cfg.ConduitRootObserverPubkey) {
			derivedScore := 0.35 - float64(minInt(idx, 25))*0.01
			_, _ = s.db.Exec(ctx, `
				UPDATE public.profiles
				SET wot_score = GREATEST(wot_score, $2),
				    wot_source_relay = COALESCE(wot_source_relay, $3)
				WHERE pubkey = $1 AND wot_updated_at IS NULL`,
				pkHex, derivedScore, sourceRelay)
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
			WHERE ml.status = 'active'
			  AND ml.visibility <> 'hidden'
			  AND ml.policy_status = 'allowed'
			  AND p.policy_status = 'allowed'
			  AND p.wot_score >= $1
			  AND ($2 = '' OR ml.search_tsv @@ websearch_to_tsquery('english', $2) OR ml.title ILIKE '%' || $7 || '%' ESCAPE '\')
			  AND ($3 = '' OR $3 = ANY(ml.categories))
			  AND ($4 = '' OR ml.pubkey = $4)
			  AND ($5 = '' OR '*' = ANY(ml.shippable_countries) OR $5 = ANY(ml.shippable_countries) OR cardinality(ml.shippable_countries) = 0)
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
			SELECT pubkey, raw_kind0_event
			FROM public.profiles
			WHERE policy_status = 'allowed'
			  AND wot_score >= $1
			  AND ($2 = '' OR search_tsv @@ websearch_to_tsquery('english', $2) OR display_name ILIKE '%' || $4 || '%' ESCAPE '\' OR name ILIKE '%' || $4 || '%' ESCAPE '\')
			ORDER BY merchant_shopping_ready DESC, wot_score DESC, readiness_score DESC
			LIMIT $3`, req.MinWoT, q, req.Limit, qLike)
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
