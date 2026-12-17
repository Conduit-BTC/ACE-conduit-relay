package reconcile

import (
	"context"
	"fmt"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Serialize market admission per organizer across relay instances. Take the
// lock in a separate statement so the next read sees the preceding commit.
func (r *Reconciler) saveMarket(ctx context.Context, db *pgxpool.Pool, ev nostr.Event, origin string) error {
	if db == nil || r == nil || r.db == nil {
		if err := r.CheckMarketHost(ctx, ev); err != nil {
			return err
		}
		return fmt.Errorf("event hosting storage unavailable")
	}
	return pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 30409))`, ev.PubKey.Hex()); err != nil {
			return err
		}
		scoped := *r
		scoped.db = tx
		if err := scoped.CheckMarketHost(ctx, ev); err != nil {
			return err
		}
		return saveEvent(ctx, tx, &scoped, ev, origin)
	})
}

type marketUsage struct {
	otherOpen int
	wasOpen   bool
	merchants []string
	rate      int
}

// CheckMarketHost is a preflight for WebSocket writes. The locked check in
// saveMarket is authoritative for both local writes and remote imports.
func (r *Reconciler) CheckMarketHost(ctx context.Context, ev nostr.Event) error {
	if r == nil || r.rules == nil {
		return fmt.Errorf("event hosting policy unavailable")
	}
	snapshot, _ := r.rules.Snapshot()
	policy := snapshot.Capabilities["event:host"]
	if !policy.Enabled || policy.AccessMode != rules.AccessSubscriberOnly || len(policy.AllowedTiers) == 0 {
		return fmt.Errorf("%w: event hosting disabled", ErrPermanentRejection)
	}
	if r.db == nil {
		return fmt.Errorf("event hosting ledger unavailable")
	}
	market, err := domain.ParseEventMarket(ev)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPermanentRejection, err)
	}
	var tiers []string
	var usage marketUsage
	err = r.db.QueryRow(ctx, `
        SELECT ARRAY(
            SELECT DISTINCT se.tier FROM public.subscriber_entitlements se
            JOIN public.profiles p ON p.pubkey = se.pubkey
            WHERE se.pubkey = $1 AND se.tier = ANY($2::text[])
              AND p.policy_status = 'allowed' AND se.status = 'active'
              AND se.starts_at <= statement_timestamp() AND se.expires_at > statement_timestamp()
        ), usage.other_open, COALESCE(m.status = 'open', false),
           m.admitted_pubkeys, COALESCE(m.collection_rate_bps, 0)
        FROM (
            SELECT count(*) AS other_open FROM public.event_markets
            WHERE organizer_pubkey = $1 AND status = 'open' AND coordinate <> $3
        ) usage
        LEFT JOIN public.event_markets m ON m.coordinate = $3`,
		market.OrganizerPubkey, policy.AllowedTiers, market.Coordinate).Scan(&tiers, &usage.otherOpen, &usage.wasOpen, &usage.merchants, &usage.rate)
	if err != nil {
		return fmt.Errorf("check event hosting entitlement: %w", err)
	}
	// One current grant must cover the entire market. Overlapping renewals
	// cannot stack capacity or combine permissions from different tiers.
	for _, name := range tiers {
		if usage.allows(snapshot.Tiers[name], market) {
			return nil
		}
	}
	return fmt.Errorf("%w: event:host subscription or capacity required", ErrPermanentRejection)
}

func (u marketUsage) allows(t rules.TierSpec, m *domain.ParsedEventMarket) bool {
	if t.OpenMarketCap <= 0 || t.MerchantsPerMarketCap <= 0 {
		return false
	}
	withinCapacity := len(m.AdmittedPubkeys) <= t.MerchantsPerMarketCap &&
		(m.Status == "closed" || u.otherOpen < t.OpenMarketCap)
	feeAllowed := m.CollectionRateBPS == 0 || t.CommercialHostingAllowed
	if withinCapacity && feeAllowed {
		return true
	}

	// After a downgrade, allow closing an existing market with its original
	// terms or reducing a free roster in steps. Never add or swap merchants.
	if !u.wasOpen || m.CollectionRateBPS > u.rate {
		return false
	}
	if m.Status != "closed" && (!feeAllowed || len(m.AdmittedPubkeys) >= len(u.merchants)) {
		return false
	}
	previous := make(map[string]bool, len(u.merchants))
	for _, pk := range u.merchants {
		previous[pk] = true
	}
	for _, pk := range m.AdmittedPubkeys {
		if !previous[pk] {
			return false
		}
	}
	return true
}
