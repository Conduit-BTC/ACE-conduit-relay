package relay

import (
	"context"
	"iter"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/khatru/policies"
	"github.com/conduit-market/newrelay/internal/brainstorm"
	"github.com/conduit-market/newrelay/internal/config"
	"github.com/conduit-market/newrelay/internal/contextvm"
	"github.com/conduit-market/newrelay/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

func NewKhatruRelay(
	cfg *config.Config,
	db *pgxpool.Pool,
	store *PostgresStore,
	bs *brainstorm.Service,
	ctxVM *contextvm.Server,
) *khatru.Relay {
	rl := khatru.NewRelay()
	rl.ServiceURL = cfg.RelayServiceURL
	rl.MaxMessageSize = 512 * 1024

	rl.Info.Name = cfg.RelayName
	rl.Info.Description = cfg.RelayDescription
	rl.Info.Software = "https://github.com/conduit-market/newrelay"
	rl.Info.Version = "1.0.0"
	rl.Info.SupportedNIPs = []any{1, 9, 11, 17, 32, 33, 42, 45, 50, 52, 59, 85, 98, 99}
	if pk, err := nostr.PubKeyFromHex(cfg.RelayPubkey); err == nil {
		rl.Info.PubKey = &pk
	}

	if ctxVM != nil {
		ctxVM.SetBroadcaster(func(ev nostr.Event) {
			rl.BroadcastEvent(ev)
		})
	}

	// 1. Write Admission & Business Rules (`OnEvent`)
	rl.OnEvent = policies.SeqEvent(
		policies.ValidateKind,
		policies.PreventLargeContent(512*1024),
		policies.PreventTimestampsInTheFuture(10*time.Minute),
		policies.RejectEventsWithBase64Media,
		policies.EventIPRateLimiter(60, time.Minute, 200),
		func(ctx context.Context, ev nostr.Event) (bool, string) {
			return enforceConduitWriteRules(ctx, cfg, db, ev)
		},
	)

	// 2. Storage & Deletion Hooks
	rl.StoreEvent = store.SaveEvent
	rl.ReplaceEvent = store.SaveEvent
	rl.DeleteEvent = store.DeleteByID
	rl.Count = store.CountEvents

	// 3. ContextVM Ephemeral MCP Transport (`kind: 25910`)
	rl.OnEphemeralEvent = func(ctx context.Context, ev nostr.Event) {
		if ctxVM != nil && ev.Kind == domain.KindCtxVMEphemeral {
			go ctxVM.HandleIncomingEvent(context.Background(), ev)
		}
	}

	// 4. NIP-42 Protected Gift-Wrap Reads (`kind: 1059`) & Request Rate Limits
	rl.OnRequest = policies.SeqRequest(
		policies.NoEmptyFilters,
		policies.FilterIPRateLimiter(60, time.Minute, 180),
		func(ctx context.Context, filter nostr.Filter) (bool, string) {
			return checkGiftWrapReadAuth(ctx, cfg, filter)
		},
	)
	rl.OnCount = func(ctx context.Context, filter nostr.Filter) (bool, string) {
		return checkGiftWrapReadAuth(ctx, cfg, filter)
	}

	// Prevent live broadcast leakage of NIP-59 gift wraps (`kind: 1059`) to unauthenticated peers
	rl.PreventBroadcast = func(ws *khatru.WebSocket, filter nostr.Filter, ev nostr.Event) bool {
		if ev.Kind == domain.KindGiftWrap && cfg.NIP42GiftWrapMode == "enforce" {
			pTag := ev.Tags.Find("p")
			if len(pTag) < 2 {
				return true
			}
			targetPK, err := nostr.PubKeyFromHex(pTag[1])
			if err != nil || !nostr.ContainsPubKey(ws.AuthedPublicKeys, targetPK) {
				return true
			}
		}
		return false
	}

	// 5. QueryStored: Routes NIP-50 Search to Brainstorm + Cache + Postgres Fallback,
	//    and standard NIP-01 filters directly to Supabase PostgreSQL.
	rl.QueryStored = func(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		if strings.TrimSpace(filter.Search) != "" && bs != nil {
			return func(yield func(nostr.Event) bool) {
				observer := cfg.ConduitRootObserverPubkey
				if authedPK, ok := khatru.GetAuthed(ctx); ok && strings.Contains(filter.Search, "observer:me") {
					filter.Search = strings.ReplaceAll(filter.Search, "observer:me", "")
					observer = authedPK.Hex()
				}

				res, err := bs.Search(ctx, brainstorm.SearchRequest{
					Scope:          "ws_nip50",
					Query:          filter.Search,
					ObserverPubkey: observer,
					MinWoT:         cfg.MinDiscoverWoT,
					Limit:          filter.Limit,
				})
				if err != nil {
					return
				}
				for _, ev := range res.RawEvents {
					// Never emit gift-wraps via NIP-50 search
					if ev.Kind == domain.KindGiftWrap {
						continue
					}
					if !yield(ev) {
						return
					}
				}
			}
		}
		return store.QueryStored(ctx, filter)
	}

	return rl
}

func enforceConduitWriteRules(ctx context.Context, cfg *config.Config, db *pgxpool.Pool, ev nostr.Event) (bool, string) {
	authorHex := ev.PubKey.Hex()

	// Restrict NIP-85 Trusted Assertions (`kind: 30382`) to trusted Brainstorm signers
	if ev.Kind == domain.KindNIP85UserAssert {
		if len(cfg.BrainstormTrustedSigners) == 0 {
			return true, "restricted: kind 30382 assertions are managed by Brainstorm sync"
		}
		allowed := false
		for _, trusted := range cfg.BrainstormTrustedSigners {
			if trusted == authorHex {
				allowed = true
				break
			}
		}
		if !allowed {
			return true, "restricted: untrusted NIP-85 assertion signer"
		}
		return false, ""
	}

	// Validate commerce schemas upfront so invalid NIP-99 / Event Market drafts fail fast
	switch ev.Kind {
	case domain.KindProductListing:
		if _, err := domain.ParseProductListing(ev); err != nil {
			return true, "invalid: " + err.Error()
		}
	case domain.KindShippingOption:
		if _, err := domain.ParseShippingOption(ev); err != nil {
			return true, "invalid: " + err.Error()
		}
	case domain.KindEventMarket:
		if _, err := domain.ParseEventMarket(ev); err != nil {
			return true, "invalid: " + err.Error()
		}
	case domain.KindMerchantBooth:
		if _, err := domain.ParseMerchantBooth(ev); err != nil {
			return true, "invalid: " + err.Error()
		}
	case domain.KindCalendarDate, domain.KindCalendarTime, domain.KindCalendarSeries:
		if _, err := domain.ParseCalendarOccurrence(ev); err != nil {
			return true, "invalid: " + err.Error()
		}
	}

	if db == nil {
		return false, ""
	}

	// Enforce Shared Foundation moderation, Brainstorm WoT threshold, and subscription tier listing quota
	if ev.Kind == domain.KindProductListing || ev.Kind == domain.KindShippingOption ||
		ev.Kind == domain.KindEventMarket || ev.Kind == domain.KindMerchantBooth {
		var wot float64
		var policyStatus, role string
		var capLimit int
		var subExp *time.Time

		err := db.QueryRow(ctx, `
			SELECT wot_score, policy_status, role, active_listing_cap, subscription_expires_at
			FROM public.profiles WHERE pubkey = $1`, authorHex).
			Scan(&wot, &policyStatus, &role, &capLimit, &subExp)
		if err == nil {
			if policyStatus == "blocked" {
				return true, "blocked: account suspended under Conduit marketplace policy"
			}
			if role != "admin" && wot < cfg.MinPublishWoT {
				return true, "blocked: insufficient Brainstorm Web of Trust score to publish commerce listings"
			}
			if subExp != nil && time.Now().After(*subExp) {
				capLimit = cfg.FreeTierListingCap
			}
		} else {
			if cfg.MinPublishWoT > 0 {
				return true, "blocked: pubkey not yet in Conduit Brainstorm Web of Trust"
			}
			capLimit = cfg.FreeTierListingCap
		}

		// Quota check for new kind:30402 listings (updates to an existing d-tag are always allowed)
		if ev.Kind == domain.KindProductListing {
			dTag := ev.Tags.GetD()
			var existing bool
			var activeCount int
			_ = db.QueryRow(ctx, `
				SELECT
					EXISTS(SELECT 1 FROM public.marketplace_listings WHERE pubkey = $1 AND d_tag = $2),
					(SELECT COUNT(*) FROM public.marketplace_listings WHERE pubkey = $1 AND status = 'active')`,
				authorHex, dTag).Scan(&existing, &activeCount)

			if !existing && activeCount >= capLimit {
				return true, "blocked: active listing cap reached; upgrade via /api/v1/subscriptions/upgrade or ContextVM"
			}
		}
	}

	return false, ""
}

func checkGiftWrapReadAuth(ctx context.Context, cfg *config.Config, filter nostr.Filter) (bool, string) {
	if cfg.NIP42GiftWrapMode != "enforce" {
		return false, ""
	}
	requestsGiftWrap := len(filter.Kinds) == 0
	for _, k := range filter.Kinds {
		if k == domain.KindGiftWrap {
			requestsGiftWrap = true
			break
		}
	}
	if !requestsGiftWrap {
		return false, ""
	}

	// If client didn't ask specifically for kind:1059 (i.e. empty kinds filter), reject ambiguous wildcard read
	if len(filter.Kinds) == 0 {
		return true, "restricted: specify explicit event kinds"
	}

	pTags := filter.Tags["p"]
	if len(pTags) != 1 {
		return true, "auth-required: kind 1059 inbox reads require exact single #p recipient filter"
	}

	targetPK, err := nostr.PubKeyFromHex(pTags[0])
	if err != nil {
		return true, "invalid: malformed #p pubkey"
	}
	if !khatru.IsAuthed(ctx, targetPK) {
		khatru.RequestAuth(ctx)
		return true, "auth-required: authenticate with NIP-42 as the #p recipient to read NIP-59 gift wraps"
	}
	return false, ""
}
