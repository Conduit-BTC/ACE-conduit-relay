package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/reconcile"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	db         *pgxpool.Pool
	reconciler *reconcile.Reconciler
}

func NewPostgresStore(db *pgxpool.Pool, reconciler *reconcile.Reconciler) *PostgresStore {
	return &PostgresStore{db: db, reconciler: reconciler}
}

func (s *PostgresStore) SaveEvent(ctx context.Context, ev nostr.Event) error {
	if s == nil || s.db == nil {
		return nil
	}
	return reconcile.SaveRawAndReconcile(ctx, s.db, s.reconciler, ev, "conduit")
}

func (s *PostgresStore) DeleteByID(ctx context.Context, id nostr.ID) error {
	_, err := s.db.Exec(ctx, `DELETE FROM public.nostr_events WHERE id = $1`, id.Hex())
	return err
}

func (s *PostgresStore) QueryStored(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
	return s.QueryStoredExcluding(ctx, filter, nil)
}

// QueryStoredExcluding is QueryStored with excludeKinds filtered out in SQL before ordering and limiting.
func (s *PostgresStore) QueryStoredExcluding(ctx context.Context, filter nostr.Filter, excludeKinds []nostr.Kind) iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		if s == nil || s.db == nil || filter.LimitZero {
			return
		}
		sqlStr, args := buildFilterSQL("SELECT id, pubkey, created_at, kind, tags, content, sig FROM public.nostr_events", filter, true, excludeKinds)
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
	return s.CountEventsExcluding(ctx, filter, nil)
}

func (s *PostgresStore) CountEventsExcluding(ctx context.Context, filter nostr.Filter, excludeKinds []nostr.Kind) (uint32, error) {
	sqlStr, args := buildFilterSQL("SELECT COUNT(*) FROM public.nostr_events", filter, false, excludeKinds)
	var cnt uint32
	err := s.db.QueryRow(ctx, sqlStr, args...).Scan(&cnt)
	return cnt, err
}

func buildFilterSQL(selectClause string, filter nostr.Filter, includeOrderAndLimit bool, excludeKinds []nostr.Kind) (string, []any) {
	clauses := []string{
		fmt.Sprintf("kind NOT IN (%d, %d)", int(domain.KindRelayAuth), int(domain.KindBlossomAuth)),
	}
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
	if len(excludeKinds) > 0 {
		ks := make([]int, 0, len(excludeKinds))
		for _, k := range excludeKinds {
			ks = append(ks, int(k))
		}
		clauses = append(clauses, "kind <> ALL("+nextArg(ks)+")")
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
