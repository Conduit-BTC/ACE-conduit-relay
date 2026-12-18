package brainstorm

import (
	"context"
	"errors"

	"fiatjaf.com/nostr"
)

var (
	ErrObserverAuth        = errors.New("personal search requires authentication")
	ErrObserverDenied      = errors.New("personal search requires a paid subscription and mutual follows for a friend's perspective")
	ErrObserverUnavailable = errors.New("personal search permissions unavailable")
)

// authorizeObserver runs before cache lookup. Only signed caller identities
// from the transport may be supplied here. Never infer one from a filter.
func (s *Service) authorizeObserver(ctx context.Context, caller, observer string) error {
	if observer == "" || observer == s.cfg.ConduitRootObserverPubkey {
		return nil
	}
	if !nostr.IsValid32ByteHex(caller) {
		return ErrObserverAuth
	}
	if s.db == nil {
		return ErrObserverUnavailable
	}

	// Both grants and both follow directions must hold in one snapshot.
	// Use the current kind 3 winners, since the derived follow table can lag a
	// replacement or retain rows after the underlying contact list is deleted.
	// Explorer gets an explicit capability without a merchant tier upgrade.
	var allowed bool
	err := s.db.QueryRow(ctx, `
  WITH paid AS (
   SELECT DISTINCT pubkey FROM public.subscriber_entitlements
   WHERE pubkey IN ($1, $2)
     AND status = 'active' AND starts_at <= now() AND expires_at > now()
     AND source IN ('l402', 'contextvm_cep8', 'turnkey_account', 'self_hosted_account')
     AND (tier IN ('craftsman', 'artisan', 'guildmaster', 'patron') OR 'wot:personal' = ANY(entitled_capabilities))
  )
  SELECT EXISTS (SELECT 1 FROM paid WHERE pubkey = $1)
   AND ($1::text = $2::text OR (
    EXISTS (SELECT 1 FROM paid WHERE pubkey = $2)
    AND EXISTS (SELECT 1 FROM public.nostr_events
                WHERE kind = 3 AND pubkey = $1 AND ('p:' || $2) = ANY(tag_values))
    AND EXISTS (SELECT 1 FROM public.nostr_events
                WHERE kind = 3 AND pubkey = $2 AND ('p:' || $1) = ANY(tag_values))
   ))`, caller, observer).Scan(&allowed)
	if err != nil {
		return ErrObserverUnavailable
	}
	if !allowed {
		return ErrObserverDenied
	}
	return nil
}
