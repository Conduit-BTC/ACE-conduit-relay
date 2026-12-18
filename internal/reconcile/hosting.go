package reconcile

import (
	"context"
	"fmt"
)

// CheckMarketHost authorizes the signing organizer at admission time.
func (r *Reconciler) CheckMarketHost(ctx context.Context, author string) error {
	if r == nil || r.db == nil {
		return fmt.Errorf("event hosting storage unavailable")
	}
	var allowed bool
	err := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT FROM private.active_grants
       WHERE pubkey=$1 AND open_market_cap>0 AND merchants_per_market_cap>0)`, author).Scan(&allowed)
	if err != nil {
		return fmt.Errorf("check event hosting entitlement: %w", err)
	}
	if !allowed {
		return fmt.Errorf("%w: market hosting permission required", ErrPermanentRejection)
	}
	return nil
}
