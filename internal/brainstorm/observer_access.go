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

// AuthorizeObserver checks whether caller may query search from observer's perspective.
func (s *Service) AuthorizeObserver(ctx context.Context, caller, observer string) error {
	return s.authorizeObserver(ctx, caller, observer)
}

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
	var allowed bool
	err := s.db.QueryRow(ctx, `
  WITH entitled AS (
   SELECT pubkey FROM private.active_grants
   WHERE pubkey IN ($1,$2) AND 'wot:personal'=ANY(entitled_capabilities)
  )
  SELECT EXISTS (SELECT 1 FROM entitled WHERE pubkey = $1)
   AND ($1::text = $2::text OR (
    EXISTS (SELECT 1 FROM entitled WHERE pubkey = $2)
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
