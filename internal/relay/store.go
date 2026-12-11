package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/conduit-market/newrelay/internal/brainstorm"
	"github.com/conduit-market/newrelay/internal/domain"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	db         *pgxpool.Pool
	reconciler *brainstorm.Reconciler
}

func NewPostgresStore(db *pgxpool.Pool, reconciler *brainstorm.Reconciler) *PostgresStore {
	return &PostgresStore{db: db, reconciler: reconciler}
}

func (s *PostgresStore) SaveEvent(ctx context.Context, ev nostr.Event) error {
	if s == nil || s.db == nil {
		return nil
	}
	if s.reconciler != nil && s.reconciler.IsEventTombstoned(ctx, ev) {
		return nil
	}

	dTag, tagVals := domain.ExtractIndexedTagValues(ev.Tags)
	tagsJSONBytes, _ := json.Marshal(ev.Tags)
	tagsJSON := string(tagsJSONBytes)
	sigHex := nostr.HexEncodeToString(ev.Sig[:])

	var cmdTag pgconn.CommandTag
	var err error
	switch {
	case ev.Kind >= 30000 && ev.Kind < 40000:
		cmdTag, err = s.db.Exec(ctx, `
			INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'conduit')
			ON CONFLICT (kind, pubkey, d_tag) WHERE (kind >= 30000 AND kind < 40000)
			DO UPDATE SET id = EXCLUDED.id, created_at = EXCLUDED.created_at, tags = EXCLUDED.tags,
			              tag_values = EXCLUDED.tag_values, content = EXCLUDED.content, sig = EXCLUDED.sig
			WHERE EXCLUDED.created_at > public.nostr_events.created_at
			   OR (EXCLUDED.created_at = public.nostr_events.created_at AND EXCLUDED.id < public.nostr_events.id)`,
			ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), dTag, tagsJSON, ensureSlice(tagVals), ev.Content, sigHex)

	case ev.Kind == 0 || ev.Kind == 3 || (ev.Kind >= 10000 && ev.Kind < 20000):
		cmdTag, err = s.db.Exec(ctx, `
			INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
			VALUES ($1, $2, $3, $4, '', $5, $6, $7, $8, 'conduit')
			ON CONFLICT (kind, pubkey) WHERE (kind IN (0, 3) OR (kind >= 10000 AND kind < 20000))
			DO UPDATE SET id = EXCLUDED.id, created_at = EXCLUDED.created_at, tags = EXCLUDED.tags,
			              tag_values = EXCLUDED.tag_values, content = EXCLUDED.content, sig = EXCLUDED.sig
			WHERE EXCLUDED.created_at > public.nostr_events.created_at
			   OR (EXCLUDED.created_at = public.nostr_events.created_at AND EXCLUDED.id < public.nostr_events.id)`,
			ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), tagsJSON, ensureSlice(tagVals), ev.Content, sigHex)

	default:
		cmdTag, err = s.db.Exec(ctx, `
			INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'conduit')
			ON CONFLICT (id) DO NOTHING`,
			ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), dTag, tagsJSON, ensureSlice(tagVals), ev.Content, sigHex)
	}
	if err != nil {
		return err
	}
	// Only reconcile into domain/social tables when a new/newer event won storage OR when retrying
	// an idempotent replaceable/addressable winner whose previous projection attempt may have failed
	// (prevents duplicate-replay inflation on reactions/comments/zaps and blocks stale older revisions).
	if cmdTag.RowsAffected() == 0 && ev.Kind != domain.KindDeletion {
		if !s.isCurrentStoredWinner(ctx, ev, dTag) {
			return nil
		}
	}

	if s.reconciler != nil {
		return s.reconciler.IngestEvent(ctx, ev, "conduit")
	}
	return nil
}

func (s *PostgresStore) isCurrentStoredWinner(ctx context.Context, ev nostr.Event, dTag string) bool {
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
		return false
	}
}

func (s *PostgresStore) DeleteByID(ctx context.Context, id nostr.ID) error {
	_, err := s.db.Exec(ctx, `DELETE FROM public.nostr_events WHERE id = $1`, id.Hex())
	return err
}

func (s *PostgresStore) QueryStored(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		if filter.LimitZero {
			return
		}
		sqlStr, args := buildFilterSQL("SELECT id, pubkey, created_at, kind, tags, content, sig FROM public.nostr_events", filter, true)
		rows, err := s.db.Query(ctx, sqlStr, args...)
		if err != nil {
			return
		}
		defer rows.Close()

		for rows.Next() {
			var idHex, pkHex, content, sigHex string
			var createdAt int64
			var kind int
			var tagsJSON []byte
			if rows.Scan(&idHex, &pkHex, &createdAt, &kind, &tagsJSON, &content, &sigHex) != nil {
				continue
			}
			id, err1 := nostr.IDFromHex(idHex)
			pk, err2 := nostr.PubKeyFromHex(pkHex)
			sigB, err3 := nostr.HexDecodeString(sigHex)
			if err1 != nil || err2 != nil || err3 != nil || len(sigB) != 64 {
				continue
			}
			var tags nostr.Tags
			_ = json.Unmarshal(tagsJSON, &tags)
			var sig [64]byte
			copy(sig[:], sigB)

			ev := nostr.Event{
				ID:        id,
				PubKey:    pk,
				CreatedAt: nostr.Timestamp(createdAt),
				Kind:      nostr.Kind(kind),
				Tags:      tags,
				Content:   content,
				Sig:       sig,
			}
			if filter.Matches(ev) {
				if !yield(ev) {
					return
				}
			}
		}
	}
}

func (s *PostgresStore) CountEvents(ctx context.Context, filter nostr.Filter) (uint32, error) {
	sqlStr, args := buildFilterSQL("SELECT COUNT(*) FROM public.nostr_events", filter, false)
	var cnt uint32
	err := s.db.QueryRow(ctx, sqlStr, args...).Scan(&cnt)
	return cnt, err
}

func buildFilterSQL(selectClause string, filter nostr.Filter, includeOrderAndLimit bool) (string, []any) {
	var clauses []string
	var args []any
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if len(filter.IDs) > 0 {
		ids := make([]string, 0, len(filter.IDs))
		for _, id := range filter.IDs {
			ids = append(ids, id.Hex())
		}
		clauses = append(clauses, "id = ANY("+nextArg(ids)+")")
	}
	if len(filter.Authors) > 0 {
		pks := make([]string, 0, len(filter.Authors))
		for _, pk := range filter.Authors {
			pks = append(pks, pk.Hex())
		}
		clauses = append(clauses, "pubkey = ANY("+nextArg(pks)+")")
	}
	if len(filter.Kinds) > 0 {
		ks := make([]int, 0, len(filter.Kinds))
		for _, k := range filter.Kinds {
			ks = append(ks, int(k))
		}
		clauses = append(clauses, "kind = ANY("+nextArg(ks)+")")
	}
	if filter.Since > 0 {
		clauses = append(clauses, "created_at >= "+nextArg(int64(filter.Since)))
	}
	if filter.Until > 0 {
		clauses = append(clauses, "created_at <= "+nextArg(int64(filter.Until)))
	}
	for tagKey, vals := range filter.Tags {
		if len(tagKey) == 1 && len(vals) > 0 {
			prefixed := make([]string, 0, len(vals))
			for _, v := range vals {
				prefixed = append(prefixed, tagKey+":"+v)
			}
			clauses = append(clauses, "tag_values && "+nextArg(prefixed)+"::text[]")
		}
	}

	q := selectClause
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	if includeOrderAndLimit {
		limit := filter.Limit
		if limit <= 0 || limit > 250 {
			limit = 100
		}
		q += " ORDER BY created_at DESC LIMIT " + nextArg(limit)
	}
	return q, args
}

func ensureSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
