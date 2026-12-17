package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Both pgxpool.Pool and pgx.Tx support reconciliation. Market writes use the
// transaction for every query, including raw storage and booth verification.
type reconcileDB interface {
	winnerRowQuerier
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Begin(context.Context) (pgx.Tx, error)
}

type Reconciler struct {
	cfg   *config.Config
	db    reconcileDB
	rules *rules.Engine
}

func NewReconciler(cfg *config.Config, db *pgxpool.Pool, engine *rules.Engine) *Reconciler {
	r := &Reconciler{cfg: cfg, rules: engine}
	if db != nil {
		r.db = db
	}
	return r
}

// IngestEvent routes any verified Nostr event into normalized domain tables for fast feed queries.
func (r *Reconciler) IngestEvent(ctx context.Context, ev nostr.Event, originRelay string) error {
	switch ev.Kind {
	case domain.KindDeletion:
		return r.ReconcileDeletion(ctx, ev)
	case domain.KindProfile:
		return r.ReconcileProfile(ctx, ev, originRelay)
	case domain.KindNIP85UserAssert:
		return r.ReconcileWoTAssertion(ctx, ev, originRelay)
	case domain.KindShippingOption:
		return r.ReconcileShippingOption(ctx, ev, originRelay)
	case domain.KindProductListing:
		return r.ReconcileListing(ctx, ev, originRelay)
	case domain.KindCalendarDate, domain.KindCalendarTime, domain.KindCalendarSeries:
		return r.ReconcileCalendarOccurrence(ctx, ev)
	case domain.KindEventMarket:
		return r.ReconcileEventMarket(ctx, ev)
	case domain.KindMerchantBooth:
		return r.ReconcileMerchantBooth(ctx, ev)
	case domain.KindLabel:
		return r.ReconcileLabel(ctx, ev, originRelay != "conduit")
	case domain.KindContacts:
		return r.ReconcileFollows(ctx, ev)
	case domain.KindReaction, domain.KindComment, domain.KindZapReceipt:
		return r.ReconcileSocialSignal(ctx, ev)
	default:
		return nil
	}
}

func (r *Reconciler) IsTombstoned(ctx context.Context, pubkey, eventID, coordinate string, createdAt int64) bool {
	if r == nil || r.db == nil {
		return false
	}
	var blocked bool
	_ = r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.event_deletions
			WHERE pubkey = $1
			  AND (
			      target_event_id = $2
			      OR (target_coordinate = $3 AND $3 <> '' AND deleted_up_to_ts >= $4)
			  )
		)`, pubkey, eventID, coordinate, createdAt).Scan(&blocked)
	return blocked
}

func (r *Reconciler) IsEventTombstoned(ctx context.Context, ev nostr.Event) bool {
	if r == nil || r.db == nil || ev.Kind == domain.KindDeletion {
		return false
	}
	pk := ev.PubKey.Hex()
	var coord string
	if ev.Kind >= 30000 && ev.Kind < 40000 {
		dTag, _ := domain.ExtractIndexedTagValues(ev.Tags)
		coord = fmt.Sprintf("%d:%s:%s", ev.Kind, pk, dTag)
	}
	return r.IsTombstoned(ctx, pk, ev.ID.Hex(), coord, int64(ev.CreatedAt))
}

func (r *Reconciler) IsTrustedAssertionSigner(ev nostr.Event) bool {
	if r == nil || r.cfg == nil || len(r.cfg.BrainstormTrustedSigners) == 0 {
		return true
	}
	return slices.Contains(r.cfg.BrainstormTrustedSigners, ev.PubKey.Hex())
}

func (r *Reconciler) evaluatePolicy(texts ...string) (status string, reason *string) {
	if r == nil || r.cfg == nil || len(r.cfg.BlockedKeywords) == 0 {
		return "allowed", nil
	}
	combined := strings.ToLower(strings.Join(texts, " "))
	for _, kw := range r.cfg.BlockedKeywords {
		if kw != "" && strings.Contains(combined, kw) {
			msg := "matched blocked keyword policy: " + kw
			return "blocked", &msg
		}
	}
	return "allowed", nil
}

func (r *Reconciler) ReconcileDeletion(ctx context.Context, ev nostr.Event) error {
	pk := ev.PubKey.Hex()
	delID := ev.ID.Hex()
	delTS := int64(ev.CreatedAt)
	var touchedShipping bool

	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "e":
			targetID := strings.ToLower(strings.TrimSpace(tag[1]))
			if !nostr.IsValid32ByteHex(targetID) {
				continue
			}
			_, _ = r.db.Exec(ctx, `
				INSERT INTO public.event_deletions (deletion_event_id, pubkey, target_event_id, deleted_up_to_ts)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (pubkey, target_event_id) WHERE target_event_id IS NOT NULL
				DO UPDATE SET deleted_up_to_ts = GREATEST(public.event_deletions.deleted_up_to_ts, EXCLUDED.deleted_up_to_ts)`,
				delID, pk, targetID, delTS)

			_, _ = r.db.Exec(ctx, `DELETE FROM public.nostr_events WHERE id = $1 AND pubkey = $2`, targetID, pk)
			_, _ = r.db.Exec(ctx, `UPDATE public.marketplace_listings SET status = 'hidden' WHERE event_id = $1 AND pubkey = $2`, targetID, pk)
			if cmd, sErr := r.db.Exec(ctx, `DELETE FROM public.shipping_options WHERE event_id = $1 AND pubkey = $2`, targetID, pk); sErr == nil && cmd.RowsAffected() > 0 {
				touchedShipping = true
			}
			_, _ = r.db.Exec(ctx, `UPDATE public.event_markets SET status = 'closed' WHERE event_id = $1 AND organizer_pubkey = $2`, targetID, pk)
			_, _ = r.db.Exec(ctx, `UPDATE public.calendar_occurrences SET status = 'cancelled' WHERE event_id = $1 AND organizer_pubkey = $2`, targetID, pk)
			_, _ = r.db.Exec(ctx, `UPDATE public.merchant_booths SET status = 'declined' WHERE event_id = $1 AND merchant_pubkey = $2`, targetID, pk)

		case "a":
			parts := strings.SplitN(tag[1], ":", 3)
			if len(parts) != 3 || strings.ToLower(strings.TrimSpace(parts[1])) != pk {
				continue
			}
			kindNum, kErr := strconv.Atoi(strings.TrimSpace(parts[0]))
			if kErr != nil || kindNum < 30000 || kindNum >= 40000 {
				continue
			}
			// Preserve the addressable `d` identifier verbatim per NIP-01 so `mug` and ` mug ` remain distinct
			dPart := parts[2]
			coord := fmt.Sprintf("%d:%s:%s", kindNum, pk, dPart)

			_, _ = r.db.Exec(ctx, `
				INSERT INTO public.event_deletions (deletion_event_id, pubkey, target_coordinate, deleted_up_to_ts)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (pubkey, target_coordinate) WHERE target_coordinate IS NOT NULL
				DO UPDATE SET deleted_up_to_ts = GREATEST(public.event_deletions.deleted_up_to_ts, EXCLUDED.deleted_up_to_ts)`,
				delID, pk, coord, delTS)

			_, _ = r.db.Exec(ctx, `DELETE FROM public.nostr_events WHERE kind = $1 AND pubkey = $2 AND d_tag = $3 AND created_at <= $4`, kindNum, pk, dPart, delTS)
			_, _ = r.db.Exec(ctx, `UPDATE public.marketplace_listings SET status = 'hidden' WHERE coordinate = $1 AND pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS)
			if cmd, sErr := r.db.Exec(ctx, `DELETE FROM public.shipping_options WHERE coordinate = $1 AND pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS); sErr == nil && cmd.RowsAffected() > 0 {
				touchedShipping = true
			}
			_, _ = r.db.Exec(ctx, `UPDATE public.event_markets SET status = 'closed' WHERE coordinate = $1 AND organizer_pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS)
			_, _ = r.db.Exec(ctx, `UPDATE public.calendar_occurrences SET status = 'cancelled' WHERE coordinate = $1 AND organizer_pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS)
			_, _ = r.db.Exec(ctx, `UPDATE public.merchant_booths SET status = 'declined' WHERE coordinate = $1 AND merchant_pubkey = $2 AND event_created_at <= $3`, coord, pk, delTS)
		}
	}
	if touchedShipping {
		r.refreshMerchantShippingDerivedState(ctx, pk)
	}
	return nil
}

func nullableStr(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func appendUnique(slice []string, val string) []string {
	for _, existing := range slice {
		if existing == val {
			return slice
		}
	}
	return append(slice, val)
}

// marshalJSONStr returns a string rather than []byte so pgx in QueryExecModeSimpleProtocol
// (required for Supabase Supavisor :6543 transaction pooling) sends text JSON instead of bytea.
func marshalJSONStr(v any) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}
