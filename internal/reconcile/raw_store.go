package reconcile

import (
	"context"
	"errors"
	"fmt"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrPermanentRejection marks deterministic input/policy rejections (such as an untrusted
// NIP-85 signer or malformed event payload) that will never succeed on retry.
var ErrPermanentRejection = errors.New("permanent event rejection")

// IsPermanentRejection reports whether err represents a deterministic input/policy rejection
// rather than a transient persistence or network failure.
func IsPermanentRejection(err error) bool {
	return errors.Is(err, ErrPermanentRejection)
}

// SaveRawAndReconcile persists a verified Nostr event into `public.nostr_events` using NIP-01
// replaceable/addressable conflict rules, then runs domain reconciliation when the event won
// storage or matches the current stored winner (repairing any interrupted projection while
// blocking stale revisions and duplicate counter replays).
func SaveRawAndReconcile(ctx context.Context, db *pgxpool.Pool, r *Reconciler, ev nostr.Event, originRelay string) error {
	if ev.Kind == domain.KindEventMarket {
		return r.saveMarket(ctx, db, ev, originRelay)
	}
	if db == nil {
		return saveEvent(ctx, nil, r, ev, originRelay)
	}
	return saveEvent(ctx, db, r, ev, originRelay)
}

func saveEvent(ctx context.Context, db reconcileDB, r *Reconciler, ev nostr.Event, originRelay string) error {
	if r != nil {
		if ev.Kind == domain.KindNIP85UserAssert && !r.IsTrustedAssertionSigner(ev) {
			return fmt.Errorf("%w: untrusted NIP-85 assertion signer %s", ErrPermanentRejection, ev.PubKey.Hex())
		}
		if r.IsEventTombstoned(ctx, ev) {
			return nil
		}
	}

	// NIP-01 ephemeral kinds (20000..29999 — including NIP-47 NWC 23194/23195, NIP-46 bunker 24133,
	// and ContextVM 25910) are live transport messages and must never be persisted to Postgres.
	if ev.Kind >= 20000 && ev.Kind < 30000 {
		return nil
	}

	if db != nil {
		var writer rawWriter = db
		var tx pgx.Tx
		// A quota rejection must roll back the raw winner as well as the projection.
		if ev.Kind == domain.KindProductListing {
			if r == nil || r.cfg == nil {
				return errors.New("missing listing reconciler")
			}
			var err error
			tx, err = db.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			writer = tx
		}
		dTag, tagVals := domain.ExtractIndexedTagValues(ev.Tags)
		tagsJSON := marshalJSONStr(ev.Tags)
		sigHex := nostr.HexEncodeToString(ev.Sig[:])

		var cmdTag pgconn.CommandTag
		var dbErr error
		switch {
		case ev.Kind >= 30000 && ev.Kind < 40000:
			cmdTag, dbErr = writer.Exec(ctx, `
				INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (kind, pubkey, d_tag) WHERE (kind >= 30000 AND kind < 40000)
				DO UPDATE SET id = EXCLUDED.id, created_at = EXCLUDED.created_at, tags = EXCLUDED.tags,
				              tag_values = EXCLUDED.tag_values, content = EXCLUDED.content, sig = EXCLUDED.sig,
				              origin_relay = CASE WHEN EXCLUDED.origin_relay = 'conduit' THEN public.nostr_events.origin_relay ELSE EXCLUDED.origin_relay END
				WHERE EXCLUDED.created_at > public.nostr_events.created_at
				   OR (EXCLUDED.created_at = public.nostr_events.created_at AND EXCLUDED.id < public.nostr_events.id)`,
				ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), dTag, tagsJSON, nonNilSlice(tagVals), ev.Content, sigHex, originRelay)

		case ev.Kind == 0 || ev.Kind == 3 || (ev.Kind >= 10000 && ev.Kind < 20000):
			cmdTag, dbErr = writer.Exec(ctx, `
				INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
				VALUES ($1, $2, $3, $4, '', $5, $6, $7, $8, $9)
				ON CONFLICT (kind, pubkey) WHERE (kind IN (0, 3) OR (kind >= 10000 AND kind < 20000))
				DO UPDATE SET id = EXCLUDED.id, created_at = EXCLUDED.created_at, tags = EXCLUDED.tags,
				              tag_values = EXCLUDED.tag_values, content = EXCLUDED.content, sig = EXCLUDED.sig,
				              origin_relay = CASE WHEN EXCLUDED.origin_relay = 'conduit' THEN public.nostr_events.origin_relay ELSE EXCLUDED.origin_relay END
				WHERE EXCLUDED.created_at > public.nostr_events.created_at
				   OR (EXCLUDED.created_at = public.nostr_events.created_at AND EXCLUDED.id < public.nostr_events.id)`,
				ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), tagsJSON, nonNilSlice(tagVals), ev.Content, sigHex, originRelay)

		default:
			cmdTag, dbErr = writer.Exec(ctx, `
				INSERT INTO public.nostr_events (id, pubkey, created_at, kind, d_tag, tags, tag_values, content, sig, origin_relay)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (id) DO NOTHING`,
				ev.ID.Hex(), ev.PubKey.Hex(), int64(ev.CreatedAt), int(ev.Kind), dTag, tagsJSON, nonNilSlice(tagVals), ev.Content, sigHex, originRelay)
		}
		if dbErr != nil {
			return dbErr
		}
		// Only reconcile into domain/social tables when a new/newer event won storage OR when retrying
		// an idempotent replaceable/addressable winner whose previous projection attempt may have failed
		// (prevents duplicate-replay inflation on reactions/comments/zaps and blocks stale older revisions).
		if cmdTag.RowsAffected() == 0 && ev.Kind != domain.KindDeletion {
			winner, winErr := isCurrentStoredWinner(ctx, writer, ev, dTag)
			if winErr != nil {
				return winErr
			}
			if !winner {
				return nil
			}
		}
		if tx != nil {
			if err := r.reconcileListing(ctx, tx, ev, originRelay); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
	}

	if r != nil {
		return r.IngestEvent(ctx, ev, originRelay)
	}
	return nil
}

type rawWriter interface {
	winnerRowQuerier
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

type winnerRowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// isCurrentStoredWinner determines whether an unchanged raw `nostr_events` write (`RowsAffected() == 0`)
// should still run idempotent domain reconciliation — repairing any unfinished projection from an
// earlier interrupted attempt while still blocking stale older revisions and non-idempotent counter replays.
func isCurrentStoredWinner(ctx context.Context, db winnerRowQuerier, ev nostr.Event, dTag string) (bool, error) {
	if db == nil {
		return false, nil
	}
	switch {
	case ev.Kind >= 30000 && ev.Kind < 40000:
		var storedID string
		err := db.QueryRow(ctx, `
			SELECT id FROM public.nostr_events
			WHERE kind = $1 AND pubkey = $2 AND d_tag = $3`,
			int(ev.Kind), ev.PubKey.Hex(), dTag).Scan(&storedID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		return storedID == ev.ID.Hex(), nil
	case ev.Kind == 0 || ev.Kind == 3 || (ev.Kind >= 10000 && ev.Kind < 20000):
		var storedID string
		err := db.QueryRow(ctx, `
			SELECT id FROM public.nostr_events
			WHERE kind = $1 AND pubkey = $2`,
			int(ev.Kind), ev.PubKey.Hex()).Scan(&storedID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		return storedID == ev.ID.Hex(), nil
	case ev.Kind == domain.KindLabel:
		return true, nil
	default:
		// Reactions, comments, and zaps increment aggregate counters in `social_signals` and must not replay
		return false, nil
	}
}
