package reconcile

import (
	"context"
	"fmt"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Serialize market admission per organizer across relay instances. Take the
// lock in a separate statement so the next read sees the preceding commit.
func (r *Reconciler) saveMarket(ctx context.Context, db *pgxpool.Pool, ev nostr.Event, origin string) error {
	if db == nil || r == nil || r.db == nil {
		return fmt.Errorf("event hosting storage unavailable")
	}
	return pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 30409))`, ev.PubKey.Hex()); err != nil {
			return err
		}
		var alreadyStored bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.event_markets WHERE event_id=$1)`, ev.ID.Hex()).Scan(&alreadyStored); err != nil {
			return err
		}
		if alreadyStored {
			return nil
		}
		scoped := *r
		scoped.db = tx
		if err := scoped.CheckMarketHost(ctx, ev); err != nil {
			return err
		}
		return saveEvent(ctx, tx, &scoped, ev, origin)
	})
}

// CheckMarketHost is a preflight for WebSocket writes. The locked check in
// saveMarket is authoritative for both local writes and remote imports.
func (r *Reconciler) CheckMarketHost(ctx context.Context, ev nostr.Event) error {
	if r == nil || r.db == nil {
		return fmt.Errorf("event hosting storage unavailable")
	}
	market, err := domain.ParseEventMarket(ev)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPermanentRejection, err)
	}
	var markets, merchants, otherOpen int
	var fees bool
	err = r.db.QueryRow(ctx, `
    SELECT open_market_cap, merchants_per_market_cap, commercial_hosting_allowed,
        (SELECT count(*) FROM public.event_markets
         WHERE organizer_pubkey=$1 AND status='open' AND coordinate<>$2)
    FROM private.active_grants WHERE pubkey=$1`, market.OrganizerPubkey, market.Coordinate).Scan(&markets, &merchants, &fees, &otherOpen)
	if err != nil && err != pgx.ErrNoRows {
		return fmt.Errorf("check market hosting: %w", err)
	}
	if markets <= 0 || merchants <= 0 || len(market.AdmittedPubkeys) > merchants ||
		(market.Status != "closed" && otherOpen >= markets) || (market.CollectionRateBPS > 0 && !fees) {
		return fmt.Errorf("%w: market exceeds hosting permissions", ErrPermanentRejection)
	}
	return nil
}
