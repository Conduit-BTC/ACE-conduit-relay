package reconcile

import (
	"context"
	"fmt"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

// CheckMarketHost authorizes the signing organizer at admission time. A stale
// profile tier or a wildcard from an old subscription cannot override the
// operator's current list of hosting tiers.
func (r *Reconciler) CheckMarketHost(ctx context.Context, author string) error {
	if r == nil || r.rules == nil {
		return fmt.Errorf("event hosting policy unavailable")
	}
	policy, ok := r.rules.Capability("event:host")
	if !ok || !policy.Enabled || policy.AccessMode != rules.AccessSubscriberOnly || len(policy.AllowedTiers) == 0 {
		return fmt.Errorf("%w: event hosting disabled", ErrPermanentRejection)
	}
	if r.db == nil {
		return fmt.Errorf("event hosting ledger unavailable")
	}
	var allowed bool
	err := r.db.QueryRow(ctx, `
        SELECT EXISTS (
            SELECT 1 FROM public.subscriber_entitlements se
            JOIN public.profiles p ON p.pubkey = se.pubkey
            WHERE se.pubkey = $1 AND se.tier = ANY($2::text[])
              AND p.policy_status = 'allowed' AND se.status = 'active'
              AND se.starts_at <= NOW() AND se.expires_at > NOW()
        )`, author, policy.AllowedTiers).Scan(&allowed)
	if err != nil {
		return fmt.Errorf("check event hosting entitlement: %w", err)
	}
	if !allowed {
		return fmt.Errorf("%w: event:host subscription required", ErrPermanentRejection)
	}
	return nil
}
