package relay

import (
	"context"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/khatru/policies"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/contextvm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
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
	rl.WriteWait = 10 * time.Second
	rl.PongWait = 60 * time.Second
	rl.PingPeriod = 45 * time.Second

	rl.Info.Name = cfg.RelayName
	rl.Info.Description = cfg.RelayDescription
	rl.Info.Software = config.RelayHTTPBaseURL(cfg.RelayServiceURL) + "/docs/"
	rl.Info.Version = "1.0.0"

	supportedNIPs := []any{1, 9, 11, 13, 17, 32, 33, 45, 50, 52, 59, 85, 98, 99}
	if cfg.NIP42AuthEnabled {
		supportedNIPs = append(supportedNIPs, 42)
	}
	rl.Info.SupportedNIPs = supportedNIPs
	if pk, err := nostr.PubKeyFromHex(cfg.RelayPubkey); err == nil {
		rl.Info.PubKey = &pk
	}

	if ctxVM != nil {
		ctxVM.SetBroadcaster(func(ev nostr.Event) {
			rl.BroadcastEvent(ev)
		})
	}

	// 0. Connection-Level Flood Protection (proxy-aware via TRUSTED_PROXY_CIDRS — never blindly trusts X-Forwarded-For)
	ipExt := security.NewIPExtractor(cfg.TrustedProxyCIDRs)
	connPerMin := max(10, cfg.WSConnRateLimitPerMin)
	connLimiter := security.NewRateLimiter(connPerMin, connPerMin*2)
	rl.RejectConnection = func(r *http.Request) bool {
		if r == nil {
			return false
		}
		return !connLimiter.Allow("wsconn:" + ipExt.ClientIP(r))
	}

	if cfg.NIP42AuthEnabled {
		// Proactively issue NIP-42 AUTH challenge on connect so any WS client can authenticate optionally or per mode
		rl.OnConnect = func(ctx context.Context) {
			khatru.RequestAuth(ctx)
		}
	} else {
		// When NIP42_AUTH_ENABLED=false in .env, strip any submitted AUTH state so NIP-42 is disabled cleanly
		rl.OnAuth = func(ctx context.Context, _ nostr.PubKey) {
			if ws := khatru.GetConnection(ctx); ws != nil {
				ws.AuthedPublicKeys = nil
			}
		}
	}

	// Enforce NIP-09 author-only deletion before DeleteEvent touches Postgres
	rl.AllowDeleting = func(_ context.Context, target, deletion nostr.Event) bool {
		return target.PubKey == deletion.PubKey
	}

	evRate := max(15, cfg.WSEventRateLimitPerMin)
	evIPLimiter := security.NewRateLimiter(evRate, evRate*2)
	evPKLimiter := security.NewRateLimiter(evRate, evRate*2)
	filterIPLimiter := security.NewRateLimiter(60, 150)
	giftWrapLimiter := security.NewRateLimiter(20, 10)

	// 1. Write Admission, Anti-Spam & Business Rules (`OnEvent`)
	rl.OnEvent = policies.SeqEvent(
		policies.ValidateKind,
		policies.PreventLargeContent(256*1024),
		policies.PreventTimestampsInTheFuture(10*time.Minute),
		policies.PreventTimestampsInThePast(365*24*time.Hour),
		policies.RejectEventsWithBase64Media,
		func(ctx context.Context, ev nostr.Event) (bool, string) {
			if ws := khatru.GetConnection(ctx); ws != nil && ws.Request != nil {
				if !evIPLimiter.Allow("evip:" + ipExt.ClientIP(ws.Request)) {
					return true, "rate-limited: slow down, please"
				}
			}
			if !evPKLimiter.Allow("evpk:" + ev.PubKey.Hex()) {
				return true, "rate-limited: slow down, please"
			}
			if reject, reason := enforceConduitWriteRules(ctx, cfg, db, bs, giftWrapLimiter, ipExt, ev); reject {
				return true, reason
			}
			if ev.Kind == domain.KindEventMarket {
				if store == nil || store.reconciler.CheckMarketHost(ctx, ev) != nil {
					return true, "blocked: check event:host grant, open markets, merchant count and fees"
				}
			}
			return false, ""
		},
	)

	// 2. Storage & Deletion Hooks
	rl.StoreEvent = store.SaveEvent
	rl.ReplaceEvent = store.SaveEvent
	rl.DeleteEvent = store.DeleteByID
	rl.Count = store.CountEvents
	if !cfg.NIP42AuthEnabled {
		rl.Count = func(ctx context.Context, filter nostr.Filter) (uint32, error) {
			return store.CountEventsExcluding(ctx, filter, privateMessageKinds())
		}
	}

	// 3. ContextVM Ephemeral MCP Transport (`kind: 25910`)
	rl.OnEphemeralEvent = func(ctx context.Context, ev nostr.Event) {
		if ctxVM != nil && ev.Kind == domain.KindCtxVMEphemeral {
			go ctxVM.HandleIncomingEvent(context.Background(), ev)
		}
	}

	// 4. NIP-42 Read Auth & Filter DoS Protection (`OnRequest` & `OnCount`)
	checkFilterRate := func(ctx context.Context) (bool, string) {
		if khatru.IsInternalCall(ctx) {
			return false, ""
		}
		if ws := khatru.GetConnection(ctx); ws != nil && ws.Request != nil {
			if !filterIPLimiter.Allow("flt:" + ipExt.ClientIP(ws.Request)) {
				return true, "rate-limited: too many subscription/count queries from this IP"
			}
		}
		return false, ""
	}
	rl.OnRequest = policies.SeqRequest(
		policies.NoEmptyFilters,
		func(ctx context.Context, filter nostr.Filter) (bool, string) {
			if reject, msg := checkFilterRate(ctx); reject {
				return true, msg
			}
			if reject, msg := validateFilterBounds(filter); reject {
				return true, msg
			}
			return checkWSReadAuth(ctx, cfg, filter)
		},
	)
	rl.OnCount = func(ctx context.Context, filter nostr.Filter) (bool, string) {
		if reject, msg := checkFilterRate(ctx); reject {
			return true, msg
		}
		if reject, msg := validateFilterBounds(filter); reject {
			return true, msg
		}
		return checkWSReadAuth(ctx, cfg, filter)
	}

	// Prevent live broadcast leakage of NIP-59 gift wraps (`kind: 1059`), private DMs/order messages,
	// auth credential events (`kind: 22242` NIP-42, `kind: 24242` Blossom), and enforce `NIP42_AUTH_MODE=all`.
	rl.PreventBroadcast = func(ws *khatru.WebSocket, _ nostr.Filter, ev nostr.Event) bool {
		if ev.Kind == domain.KindRelayAuth || ev.Kind == domain.KindBlossomAuth {
			return true
		}
		if cfg.NIP42AuthEnabled && cfg.NIP42AuthMode == "all" && len(ws.AuthedPublicKeys) == 0 {
			return true
		}
		if !cfg.NIP42AuthEnabled && (ev.Kind == domain.KindGiftWrap || isPrivateDirectMessageKind(ev.Kind)) {
			// Without NIP-42 no subscriber can prove it is a participant, so private kinds are never broadcast.
			return true
		}
		if ev.Kind == domain.KindGiftWrap && cfg.NIP42AuthEnabled {
			pTag := ev.Tags.Find("p")
			if len(pTag) < 2 {
				return true
			}
			targetPK, err := nostr.PubKeyFromHex(pTag[1])
			if err != nil || !nostr.ContainsPubKey(ws.AuthedPublicKeys, targetPK) {
				return true
			}
		}
		if isPrivateDirectMessageKind(ev.Kind) && cfg.NIP42AuthEnabled {
			if nostr.ContainsPubKey(ws.AuthedPublicKeys, ev.PubKey) {
				return false
			}
			for _, tag := range ev.Tags {
				if len(tag) >= 2 && tag[0] == "p" {
					if targetPK, err := nostr.PubKeyFromHex(tag[1]); err == nil && nostr.ContainsPubKey(ws.AuthedPublicKeys, targetPK) {
						return false
					}
				}
			}
			return true
		}
		return false
	}

	// 5. QueryStored: Routes NIP-50 Search to Brainstorm + Cache + Postgres Fallback,
	//    and standard NIP-01 filters directly to Supabase PostgreSQL.
	rl.QueryStored = func(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
		if strings.TrimSpace(filter.Search) != "" && bs != nil {
			return func(yield func(nostr.Event) bool) {
				q := security.SanitizeSearchQuery(filter.Search, 256)
				observer := cfg.ConduitRootObserverPubkey
				if cfg.NIP42AuthEnabled {
					if authedPK, ok := khatru.GetAuthed(ctx); ok && strings.Contains(q, "observer:me") {
						q = strings.TrimSpace(strings.ReplaceAll(q, "observer:me", ""))
						observer = authedPK.Hex()
					}
				}

				res, err := bs.Search(ctx, brainstorm.SearchRequest{
					Scope:          "ws_nip50",
					Query:          q,
					ObserverPubkey: observer,
					MinWoT:         cfg.MinDiscoverWoT,
					Limit:          min(max(filter.Limit, 1), 100),
				})
				if err != nil {
					return
				}
				for _, ev := range res.RawEvents {
					if ev.Kind == domain.KindGiftWrap || isPrivateDirectMessageKind(ev.Kind) {
						continue
					}
					if !yield(ev) {
						return
					}
				}
			}
		}
		if !cfg.NIP42AuthEnabled {
			// Exclude private kinds in SQL (before ORDER BY/LIMIT) so kind-less filters still fill their limit with public events.
			return store.QueryStoredExcluding(ctx, filter, privateMessageKinds())
		}
		return store.QueryStored(ctx, filter)
	}

	return rl
}

func validateFilterBounds(filter nostr.Filter) (bool, string) {
	if len(filter.IDs) > 100 || len(filter.Authors) > 100 || len(filter.Kinds) > 30 {
		return true, "invalid: filter exceeds maximum array bounds (max 100 ids/authors, 30 kinds)"
	}
	if len(filter.Tags) > 12 {
		return true, "invalid: too many tag filters"
	}
	for _, vals := range filter.Tags {
		if len(vals) > 100 {
			return true, "invalid: tag filter exceeds 100 values"
		}
	}
	return false, ""
}

func enforceConduitWriteRules(
	ctx context.Context,
	cfg *config.Config,
	db *pgxpool.Pool,
	bs *brainstorm.Service,
	giftWrapLimiter *security.RateLimiter,
	ipExt *security.IPExtractor,
	ev nostr.Event,
) (bool, string) {
	// 1. Strict Marketplace & Agentic Commerce Kind Allowlist + valid signature check
	if !allowedMarketplaceKinds[ev.Kind] {
		return true, fmt.Sprintf("blocked: event kind %d is not accepted on ACE Relay", ev.Kind)
	}
	if !ev.CheckID() || !ev.VerifySignature() {
		return true, "invalid: event must have a valid id and signature"
	}

	// 2. Cap tag count & individual tag size to prevent GIN index amplification DoS
	maxTags := 200
	if cfg.MaxEventTags > 0 {
		maxTags = cfg.MaxEventTags
	}
	if len(ev.Tags) > maxTags {
		return true, fmt.Sprintf("invalid: event exceeds maximum tag count (%d)", maxTags)
	}
	for _, t := range ev.Tags {
		maxElems := 16
		maxElemLen := 4096
		if len(t) > 0 {
			switch {
			case ev.Kind == domain.KindShippingOption && (t[0] == "country" || t[0] == "region"):
				maxElems = 260
			case ev.Kind == domain.KindShippingOption && t[0] == "conduit_shipping_policy":
				maxElemLen = 65536
			case ev.Kind == domain.KindProductListing && t[0] == "conduit_shipping_adjustments":
				maxElemLen = 16384
			}
		}
		if len(t) > maxElems {
			return true, "invalid: tag tuple has too many elements"
		}
		for _, elem := range t {
			if len(elem) > maxElemLen {
				return true, fmt.Sprintf("invalid: tag element exceeds %d bytes", maxElemLen)
			}
		}
	}

	// Ephemeral private kinds (NWC requests/responses, NIP-46 bunker) are never stored and cannot be broadcast
	// without NIP-42, so accepting them would report a delivery that can never happen.
	if !cfg.NIP42AuthEnabled && isPrivateDirectMessageKind(ev.Kind) && ev.Kind >= 20000 && ev.Kind < 30000 {
		return true, "restricted: ephemeral private kinds require NIP-42 participant authentication, which is disabled on this relay"
	}

	// 3. Configurable NIP-42 Write Enforcement (`NIP42_AUTH_MODE="writes" | "all"`)
	if cfg.NIP42AuthEnabled && (cfg.NIP42AuthMode == "writes" || cfg.NIP42AuthMode == "all") {
		if ev.Kind == domain.KindGiftWrap {
			// NIP-59 gift wraps are signed by one-time ephemeral keys; require the WS session itself to be NIP-42 authenticated
			if len(khatru.GetAllAuthed(ctx)) == 0 {
				khatru.RequestAuth(ctx)
				return true, "auth-required: authenticate WebSocket via NIP-42 before publishing events"
			}
		} else if !khatru.IsAuthed(ctx, ev.PubKey) {
			khatru.RequestAuth(ctx)
			return true, "auth-required: authenticate via NIP-42 as the event pubkey to publish"
		}
	}

	authorHex := ev.PubKey.Hex()

	// 4. Protect ContextVM Server Announcements (`11316` & `11317`) against spoofing
	if ev.Kind == domain.KindCtxVMServer || ev.Kind == domain.KindCtxVMToolsList {
		if cfg.RelayPubkey == "" || authorHex != cfg.RelayPubkey {
			return true, "restricted: ContextVM server announcements may only be published by ACE Relay pubkey"
		}
		return false, ""
	}

	// 5. Harden NIP-59 Gift Wraps (`kind: 1059`) against spam floods & optional NIP-13 PoW
	if ev.Kind == domain.KindGiftWrap {
		if len(ev.Content) > 128*1024 {
			return true, "invalid: gift wrap exceeds 128KB limit"
		}
		pTag := ev.Tags.Find("p")
		if len(pTag) < 2 || !nostr.IsValid32ByteHex(pTag[1]) {
			return true, "invalid: kind 1059 gift wrap requires valid 64-hex #p recipient tag"
		}
		if cfg.MinGiftWrapPoWBits > 0 && security.CountLeadingZeroBits(ev.ID) < cfg.MinGiftWrapPoWBits {
			return true, fmt.Sprintf("pow: kind 1059 requires at least %d bits of NIP-13 Proof-of-Work", cfg.MinGiftWrapPoWBits)
		}
		if ws := khatru.GetConnection(ctx); ws != nil && ws.Request != nil && giftWrapLimiter != nil {
			ip := ipExt.ClientIP(ws.Request)
			if !giftWrapLimiter.Allow("gw:" + ip) {
				return true, "rate-limited: too many kind 1059 gift wraps from this IP"
			}
		}
		return false, ""
	}

	// 6. Restrict NIP-85 Trusted Assertions (`kind: 30382`) to trusted Brainstorm signers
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

	// 7. Validate commerce & protocol schemas upfront so invalid drafts or unauthorized deletions fail fast
	var parsedListing *domain.ParsedProductListing
	switch ev.Kind {
	case domain.KindProfile:
		if _, err := domain.ParseProfile(ev); err != nil {
			return true, "invalid: " + err.Error()
		}
	case domain.KindDeletion:
		hasTarget := false
		for _, tag := range ev.Tags {
			if len(tag) < 2 {
				continue
			}
			switch tag[0] {
			case "e":
				if !nostr.IsValid32ByteHex(strings.TrimSpace(tag[1])) {
					return true, "invalid: kind 5 e tag must be 64-char hex event id"
				}
				hasTarget = true
			case "a":
				parts := strings.SplitN(tag[1], ":", 3)
				if len(parts) != 3 {
					return true, "invalid: kind 5 a tag must be <kind>:<pubkey>:<d>"
				}
				if _, kErr := strconv.Atoi(strings.TrimSpace(parts[0])); kErr != nil {
					return true, "invalid: kind 5 a tag kind must be numeric"
				}
				if strings.ToLower(strings.TrimSpace(parts[1])) != authorHex {
					return true, "blocked: cannot delete addressable coordinates belonging to another pubkey"
				}
				hasTarget = true
			}
		}
		if !hasTarget {
			return true, "invalid: kind 5 deletion requires at least one e or a target tag"
		}
	case domain.KindProductListing:
		pl, err := domain.ParseProductListing(ev)
		if err != nil {
			return true, "invalid: " + err.Error()
		}
		parsedListing = pl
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

	// 8. Enforce Shared Foundation moderation across all author-attributed writes,
	//    plus Brainstorm WoT threshold and subscription tier listing quota on commerce kinds.
	isCommerceKind := ev.Kind == domain.KindProductListing || ev.Kind == domain.KindShippingOption ||
		ev.Kind == domain.KindEventMarket || ev.Kind == domain.KindMerchantBooth

	var wot float64
	var policyStatus, role, subTier string
	var capLimit int
	var subExp, wotUpdatedAt *time.Time

	readProfile := func() error {
		return db.QueryRow(ctx, `
			SELECT wot_score, policy_status, role, subscription_tier, active_listing_cap, subscription_expires_at, wot_updated_at
			FROM public.profiles WHERE pubkey = $1`, authorHex).
			Scan(&wot, &policyStatus, &role, &subTier, &capLimit, &subExp, &wotUpdatedAt)
	}

	profErr := readProfile()
	if profErr == nil && policyStatus == "blocked" {
		return true, "blocked: account suspended under ACE Relay marketplace policy"
	}

	// On-demand NIP-85 WoT lookup for commerce and profile writes when the author has not yet been hydrated
	// or falls below the publish threshold locally.
	if bs != nil && (isCommerceKind || ev.Kind == domain.KindProfile) &&
		(profErr != nil || wotUpdatedAt == nil || (isCommerceKind && wot < cfg.MinPublishWoT)) {
		if lookedUpScore, ok := bs.LookupAndReconcileWoT(ctx, authorHex); ok {
			if reErr := readProfile(); reErr == nil {
				profErr = nil
				if policyStatus == "blocked" {
					return true, "blocked: account suspended under ACE Relay marketplace policy"
				}
			} else {
				wot = lookedUpScore
			}
		}
	}

	if isCommerceKind {
		if profErr == nil {
			if role != "admin" && wot < cfg.MinPublishWoT {
				return true, "blocked: insufficient Brainstorm Web of Trust score to publish commerce listings"
			}
			capLimit = effectiveListingCap(subTier, capLimit, subExp, cfg.FreeTierListingCap, time.Now())
		} else {
			if cfg.MinPublishWoT > 0 {
				return true, "blocked: pubkey not yet in Conduit Brainstorm Web of Trust"
			}
			capLimit = cfg.FreeTierListingCap
		}

		// Quota check for new kind:30402 listings using the canonical parsed d-tag
		// (updates to an existing d-tag are always allowed)
		if ev.Kind == domain.KindProductListing && parsedListing != nil {
			var existing bool
			var activeCount int
			_ = db.QueryRow(ctx, `
				SELECT
					EXISTS(SELECT 1 FROM public.marketplace_listings WHERE pubkey = $1 AND d_tag = $2),
					(SELECT COUNT(*) FROM public.marketplace_listings WHERE pubkey = $1 AND status = 'active')`,
				authorHex, parsedListing.DTag).Scan(&existing, &activeCount)

			if !existing && activeCount >= capLimit {
				return true, "blocked: active listing cap reached; upgrade via /api/v1/subscriptions/upgrade or ContextVM"
			}
		}
	}

	return false, ""
}

func effectiveListingCap(tier string, storedCap int, subExp *time.Time, freeCap int, now time.Time) int {
	t := strings.ToLower(strings.TrimSpace(tier))
	if t == "" || t == "free" || (subExp != nil && now.After(*subExp)) {
		return freeCap
	}
	if storedCap < 0 {
		return 0
	}
	return storedCap
}

var privateDirectMessageKinds = []nostr.Kind{
	domain.KindLegacyDM, domain.KindSeal, domain.KindChatMessage,
	domain.KindFileMessage, domain.KindOrderMessage, domain.KindPaymentReceipt,
	domain.KindNIP47Request, domain.KindNIP47Response, domain.KindNIP46Bunker,
}

func isPrivateDirectMessageKind(k nostr.Kind) bool {
	return slices.Contains(privateDirectMessageKinds, k)
}

// privateMessageKinds lists every kind that requires NIP-42 participant authentication to read or receive.
func privateMessageKinds() []nostr.Kind {
	return append([]nostr.Kind{domain.KindGiftWrap}, privateDirectMessageKinds...)
}

func checkWSReadAuth(ctx context.Context, cfg *config.Config, filter nostr.Filter) (bool, string) {
	for _, k := range filter.Kinds {
		if k == domain.KindRelayAuth || k == domain.KindBlossomAuth {
			return true, "restricted: authentication credential kinds cannot be queried"
		}
	}
	if !cfg.NIP42AuthEnabled {
		for _, k := range filter.Kinds {
			if k == domain.KindGiftWrap || isPrivateDirectMessageKind(k) {
				return true, "restricted: private message kinds require NIP-42 participant authentication, which is disabled on this relay"
			}
		}
		return false, ""
	}

	if cfg.NIP42AuthMode == "all" && len(khatru.GetAllAuthed(ctx)) == 0 {
		khatru.RequestAuth(ctx)
		return true, "auth-required: authenticate via NIP-42 to query ACE Relay"
	}

	if len(filter.Kinds) == 0 {
		return true, "restricted: specify explicit event kinds"
	}

	var requestsGiftWrap, requestsPrivateDM bool
	for _, k := range filter.Kinds {
		if k == domain.KindGiftWrap {
			requestsGiftWrap = true
		}
		if isPrivateDirectMessageKind(k) {
			requestsPrivateDM = true
		}
	}

	if requestsGiftWrap {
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
	}

	if requestsPrivateDM {
		authedAsAuthor := len(filter.Authors) == 1 && khatru.IsAuthed(ctx, filter.Authors[0])
		authedAsRecipient := false
		if pTags := filter.Tags["p"]; len(pTags) == 1 {
			targetPK, err := nostr.PubKeyFromHex(pTags[0])
			if err != nil {
				return true, "invalid: malformed #p pubkey"
			}
			authedAsRecipient = khatru.IsAuthed(ctx, targetPK)
		}
		if !authedAsAuthor && !authedAsRecipient {
			khatru.RequestAuth(ctx)
			return true, "auth-required: authenticate with NIP-42 as sender or #p recipient to read private messages"
		}
	}
	return false, ""
}
