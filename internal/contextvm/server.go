package contextvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"github.com/conduit-market/newrelay/internal/brainstorm"
	"github.com/conduit-market/newrelay/internal/config"
	"github.com/conduit-market/newrelay/internal/domain"
	"github.com/conduit-market/newrelay/internal/payments"
	"github.com/conduit-market/newrelay/internal/rules"
	"github.com/conduit-market/newrelay/internal/security"
	"github.com/jackc/pgx/v5/pgxpool"
)

const MCPProtocolVersion = "2025-07-02"
const maxCtxVMContentBytes = 128 * 1024
const maxTransparentWatchers = 32

type ToolSpec struct {
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	PriceSats     int64          `json:"-"`
	CapabilityKey string         `json:"-"`
	InputSchema   map[string]any `json:"inputSchema"`
}

type Server struct {
	cfg            *config.Config
	db             *pgxpool.Pool
	bs             *brainstorm.Service
	l402           *payments.L402Service
	rules          *rules.Engine
	serverSK       nostr.SecretKey
	serverPK       nostr.PubKey
	hasKey         bool
	broadcastFn    func(ev nostr.Event)
	rateLimiter    *security.RateLimiter
	replay         *security.ReplayGuard
	watcherSem     chan struct{}
	activeWatchers sync.Map
}

func NewServer(
	cfg *config.Config,
	db *pgxpool.Pool,
	bs *brainstorm.Service,
	l402 *payments.L402Service,
) *Server {
	perMin := 20
	if cfg != nil && cfg.ContextVMRateLimitPerMin > 0 {
		perMin = cfg.ContextVMRateLimitPerMin
	}
	s := &Server{
		cfg:         cfg,
		db:          db,
		bs:          bs,
		l402:        l402,
		rules:       rules.NewEngine(cfg),
		rateLimiter: security.NewRateLimiter(perMin, max(4, perMin/3)),
		replay:      security.NewReplayGuard(32768),
		watcherSem:  make(chan struct{}, maxTransparentWatchers),
	}
	if cfg.RelayPrivkey != "" {
		if sk, err := nostr.SecretKeyFromHex(cfg.RelayPrivkey); err == nil {
			s.serverSK = sk
			s.serverPK = nostr.GetPublicKey(sk)
			s.hasKey = true
		}
	}
	return s
}

func (s *Server) SetRulesEngine(re *rules.Engine) {
	if re != nil {
		s.rules = re
	}
}

func (s *Server) SetBroadcaster(fn func(ev nostr.Event)) {
	s.broadcastFn = fn
}

func (s *Server) Tools() []ToolSpec {
	proPrice := s.cfg.ProTierPriceSats
	wotPrice := s.cfg.WoTExportPriceSats
	if s.rules != nil {
		if c, ok := s.rules.Capability("subscription:pro"); ok && c.PriceSats > 0 {
			proPrice = c.PriceSats
		}
		if c, ok := s.rules.Capability("wot:export"); ok && c.PriceSats > 0 {
			wotPrice = c.PriceSats
		}
	}

	return []ToolSpec{
		{
			Name:          "search_marketplace",
			Description:   "Search WoT-ranked NIP-99 products, merchants, and event markets on ACE Relay",
			PriceSats:     0,
			CapabilityKey: "feed:search",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":   map[string]any{"type": "string"},
					"scope":   map[string]any{"type": "string", "enum": []string{"all", "products", "merchants", "events"}},
					"country": map[string]any{"type": "string", "description": "ISO 3166-1 alpha-2 shopper country"},
					"limit":   map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "get_merchant_profile",
			Description: "Fetch enriched Conduit merchant profile, shopping readiness, and Brainstorm WoT score",
			PriceSats:   0,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"pubkey"},
				"properties": map[string]any{
					"pubkey": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:          "upgrade_merchant_subscription",
			Description:   "Upgrade a merchant pubkey to Pro listing quota via CEP-8 / L402 Lightning settlement",
			PriceSats:     proPrice,
			CapabilityKey: "subscription:pro",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"pubkey"},
				"properties": map[string]any{
					"pubkey": map[string]any{"type": "string"},
					"tier":   map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:          "export_wot_dataset",
			Description:   "Subscriber-included or paid bulk export of reconciled Conduit merchant WoT rankings and readiness scores",
			PriceSats:     wotPrice,
			CapabilityKey: "wot:export",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"min_wot": map[string]any{"type": "number"},
					"limit":   map[string]any{"type": "integer"},
				},
			},
		},
	}
}

// DiscoveryTags returns CEP-6 + CEP-8 public discovery tags.
func (s *Server) DiscoveryTags() nostr.Tags {
	tags := nostr.Tags{
		{"name", s.cfg.RelayName},
		{"about", s.cfg.RelayDescription},
		{"website", s.cfg.RelayServiceURL},
		{"pmi", "bitcoin-lightning-bolt11"},
		{"pmi", "l402"},
		{"payment_interaction", "explicit_gating"},
	}
	if s.cfg.ContextVMSupportEncryption {
		tags = append(tags, nostr.Tag{"support_encryption"})
	}
	return tags
}

// BuildAnnouncementEvents constructs CEP-6 kind:11316 (Server) and kind:11317 (Tools List with CEP-8 `cap` tags).
func (s *Server) BuildAnnouncementEvents() (serverEv nostr.Event, toolsEv nostr.Event, err error) {
	if !s.hasKey {
		return serverEv, toolsEv, fmt.Errorf("RELAY_PRIVKEY required to sign ContextVM announcements")
	}

	serverContent, _ := json.Marshal(map[string]any{
		"protocolVersion": MCPProtocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{
			"name":    s.cfg.RelayName,
			"version": "1.0.0",
		},
		"instructions": "ACE Relay (Agentic Commerce Engine Relay) MCP Server over Nostr (ContextVM CEP-6/CEP-8 + L402).",
	})

	serverEv = nostr.Event{
		PubKey:    s.serverPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCtxVMServer,
		Tags:      s.DiscoveryTags(),
		Content:   string(serverContent),
	}
	if err := serverEv.Sign(s.serverSK); err != nil {
		return serverEv, toolsEv, err
	}

	tools := s.Tools()
	toolTags := nostr.Tags{
		{"pmi", "bitcoin-lightning-bolt11"},
		{"pmi", "l402"},
	}
	for _, t := range tools {
		toolTags = append(toolTags, nostr.Tag{"cap", "tool:" + t.Name, strconv.FormatInt(t.PriceSats, 10), "sats"})
	}
	toolsContent, _ := json.Marshal(map[string]any{"tools": tools})

	toolsEv = nostr.Event{
		PubKey:    s.serverPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCtxVMToolsList,
		Tags:      toolTags,
		Content:   string(toolsContent),
	}
	if err := toolsEv.Sign(s.serverSK); err != nil {
		return serverEv, toolsEv, err
	}
	return serverEv, toolsEv, nil
}

// PublishAnnouncements publishes CEP-6 replaceable kinds 11316 & 11317 locally and to configured relays.
func (s *Server) PublishAnnouncements(ctx context.Context, localSave func(context.Context, nostr.Event) error) {
	if !s.cfg.ContextVMEnabled || !s.hasKey {
		return
	}
	srvEv, toolsEv, err := s.BuildAnnouncementEvents()
	if err != nil {
		log.Printf("[contextvm] build announcement failed: %v", err)
		return
	}

	if localSave != nil {
		_ = localSave(ctx, srvEv)
		_ = localSave(ctx, toolsEv)
	}

	for _, url := range s.cfg.ContextVMAnnounceRelays {
		pubCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		r, err := nostr.RelayConnect(pubCtx, url, nostr.RelayOptions{})
		if err == nil {
			_ = r.Publish(pubCtx, srvEv)
			_ = r.Publish(pubCtx, toolsEv)
			r.Close()
			log.Printf("[contextvm] published CEP-6/CEP-8 11316 & 11317 announcements to %s", url)
		}
		cancel()
	}
}

type jsonRPCRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id,omitempty"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params,omitempty"`
}

// HandleIncomingEvent processes ContextVM kind:25910 MCP requests arriving over Khatru WebSocket.
func (s *Server) HandleIncomingEvent(ctx context.Context, ev nostr.Event) {
	if !s.cfg.ContextVMEnabled || !s.hasKey || ev.Kind != domain.KindCtxVMEphemeral {
		return
	}
	if len(ev.Content) > maxCtxVMContentBytes {
		return
	}
	if !ev.CheckID() || !ev.VerifySignature() {
		return
	}
	// Reject stale or future-dated ephemeral tool calls (±120s) and block packet replay
	if math.Abs(float64(time.Now().Unix()-int64(ev.CreatedAt))) > 120 {
		return
	}
	pTag := ev.Tags.Find("p")
	if len(pTag) < 2 || strings.ToLower(pTag[1]) != s.serverPK.Hex() {
		return
	}
	if !s.replay.ClaimOnce("ctxvm:"+ev.ID.Hex(), 5*time.Minute) {
		return
	}
	clientPKHex := ev.PubKey.Hex()
	if !s.rateLimiter.Allow(clientPKHex) {
		return
	}

	plaintext := ev.Content
	encrypted := false
	if !strings.HasPrefix(strings.TrimSpace(plaintext), "{") {
		convKey, err := nip44.GenerateConversationKey(ev.PubKey, s.serverSK)
		if err != nil {
			return
		}
		dec, err := nip44.Decrypt(ev.Content, convKey)
		if err != nil {
			return
		}
		plaintext = dec
		encrypted = true
	}

	var rpcReq jsonRPCRequest
	if err := json.Unmarshal([]byte(plaintext), &rpcReq); err != nil {
		return
	}

	mode, modeChanged, modeErr := s.negotiateSessionMode(ctx, clientPKHex, ev.Tags)
	if modeErr != nil {
		s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, nil, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"error": map[string]any{
				"code":    -32602,
				"message": "Unsupported payment_interaction",
				"data": map[string]any{
					"requested": modeErr.Error(),
					"supported": []string{"transparent", "explicit_gating"},
				},
			},
		})
		return
	}

	var extraTags nostr.Tags
	if modeChanged && mode == "explicit_gating" {
		extraTags = append(extraTags, nostr.Tag{"payment_interaction", "explicit_gating"})
	}

	switch rpcReq.Method {
	case "initialize":
		extraTags = append(extraTags, s.DiscoveryTags()...)
		s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"result": map[string]any{
				"protocolVersion": MCPProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": s.cfg.RelayName, "version": "1.0.0"},
			},
		})

	case "tools/list":
		tools := s.Tools()
		for _, t := range tools {
			extraTags = append(extraTags, nostr.Tag{"cap", "tool:" + t.Name, strconv.FormatInt(t.PriceSats, 10), "sats"})
		}
		s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"result":  map[string]any{"tools": tools},
		})

	case "tools/call":
		s.handleToolCall(ctx, ev, rpcReq, mode, encrypted, extraTags)
	}
}

func (s *Server) handleToolCall(
	ctx context.Context,
	ev nostr.Event,
	rpcReq jsonRPCRequest,
	mode string,
	encrypted bool,
	extraTags nostr.Tags,
) {
	toolName, _ := rpcReq.Params["name"].(string)
	args, _ := rpcReq.Params["arguments"].(map[string]any)
	if args == nil {
		args = map[string]any{}
	}

	var spec *ToolSpec
	for _, t := range s.Tools() {
		if t.Name == toolName {
			tc := t
			spec = &tc
			break
		}
	}
	if spec == nil {
		s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"error":   map[string]any{"code": -32601, "message": "Unknown tool: " + toolName},
		})
		return
	}

	// Dynamically enforce tier-specific pricing on `upgrade_merchant_subscription`
	if toolName == "upgrade_merchant_subscription" && s.rules != nil {
		reqTier, _ := args["tier"].(string)
		reqTier = strings.ToLower(strings.TrimSpace(reqTier))
		if reqTier == "" {
			reqTier = "pro"
		}
		tSpec, ok := s.rules.Tier(reqTier)
		if !ok || tSpec.PriceSats <= 0 {
			s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"error":   map[string]any{"code": -32602, "message": "Unknown or non-purchasable subscription tier: " + reqTier},
			})
			return
		}
		spec.PriceSats = tSpec.PriceSats
	}
	// Validate tool arguments & caller authorization BEFORE minting or consuming any Lightning payment
	if argErr := s.validateToolArgs(ctx, ev.PubKey.Hex(), toolName, args); argErr != nil {
		s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"error":   map[string]any{"code": -32602, "message": argErr.Error()},
		})
		return
	}

	var settledPaymentHash string
	if spec.PriceSats > 0 {
		capability := "tool:" + spec.Name
		invHash := hashInvocation(toolName, args)

		paid := false
		// 0. Check JSON Ruleset subscriber entitlement first (for `subscriber_or_l402` capabilities)
		if spec.CapabilityKey != "" && s.rules != nil {
			if pol, ok := s.rules.Capability(spec.CapabilityKey); ok && pol.AccessMode == rules.AccessSubscriberOrL402 {
				if entitled, _ := s.rules.IsSubscriberEntitled(ctx, s.db, ev.PubKey.Hex(), spec.CapabilityKey); entitled {
					paid = true
				}
			}
		}

		// 1. Check CEP-8 direct_payment bearer L402 optimization tag: ["direct_payment", "l402", "<mac>:<preimage>"]
		if !paid {
			if dp := ev.Tags.Find("direct_payment"); len(dp) >= 3 && strings.EqualFold(dp[1], "l402") && s.l402 != nil {
				if pHash, _, err := s.l402.VerifyAndConsumeL402TokenForActor(ctx, dp[2], capability, spec.PriceSats, ev.PubKey.Hex()); err == nil {
					paid = true
					settledPaymentHash = pHash
				}
			}
		}

		// 2. Check existing explicit_gating authorization for (client_pubkey, capability, amount, invocation_hash)
		if !paid && mode == "explicit_gating" {
			if pHash, ok := s.consumeExplicitGrantIfSettled(ctx, ev.PubKey.Hex(), capability, spec.PriceSats, invHash); ok {
				paid = true
				settledPaymentHash = pHash
			}
		}

		if !paid {
			if s.l402 == nil {
				s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
					"jsonrpc": "2.0",
					"id":      rpcReq.ID,
					"error":   map[string]any{"code": -32000, "message": "Lightning payment backend unavailable"},
				})
				return
			}

			bundle, err := s.l402.MintChallenge(ctx, "contextvm_cep8", capability, spec.PriceSats, ev.PubKey.Hex(), ev.ID.Hex(), invHash)
			if err != nil {
				s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
					"jsonrpc": "2.0",
					"id":      rpcReq.ID,
					"error":   map[string]any{"code": -32000, "message": err.Error()},
				})
				return
			}

			if mode == "explicit_gating" {
				s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
					"jsonrpc": "2.0",
					"id":      rpcReq.ID,
					"error": map[string]any{
						"code":    -32002,
						"message": "Payment Required",
						"data": map[string]any{
							"capability":   capability,
							"amount_sats":  bundle.AmountSats,
							"payment_hash": bundle.PaymentHash,
							"options": []map[string]any{
								{
									"pmi":         "bitcoin-lightning-bolt11",
									"amount":      bundle.AmountSats,
									"pay_req":     bundle.Bolt11,
									"ttl":         int(s.cfg.L402InvoiceTTL.Seconds()),
									"description": "Conduit MCP: " + toolName,
								},
								{
									"pmi":      "l402",
									"macaroon": bundle.MacaroonB64,
									"pay_req":  bundle.Bolt11,
								},
							},
						},
					},
				})
				return
			}

			// CEP-8 `transparent` mode: bound background watchers to prevent goroutine/wallet-polling DoS
			if _, alreadyWatching := s.activeWatchers.LoadOrStore(ev.PubKey.Hex(), true); alreadyWatching {
				s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
					"jsonrpc": "2.0",
					"id":      rpcReq.ID,
					"error":   map[string]any{"code": -32000, "message": "another transparent payment is already awaiting settlement for this pubkey"},
				})
				return
			}
			select {
			case s.watcherSem <- struct{}{}:
			default:
				s.activeWatchers.Delete(ev.PubKey.Hex())
				s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
					"jsonrpc": "2.0",
					"id":      rpcReq.ID,
					"error":   map[string]any{"code": -32000, "message": "transparent payment queue full; use explicit_gating or direct_payment"},
				})
				return
			}

			s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
				"method": "notifications/payment_required",
				"params": map[string]any{
					"amount":      bundle.AmountSats,
					"pay_req":     bundle.Bolt11,
					"description": "ACE Relay MCP: " + toolName,
					"pmi":         "bitcoin-lightning-bolt11",
					"ttl":         int(s.cfg.L402InvoiceTTL.Seconds()),
					"_meta": map[string]any{
						"payment_hash":  bundle.PaymentHash,
						"l402_macaroon": bundle.MacaroonB64,
					},
				},
			})

			go s.awaitTransparentPaymentAndFulfill(ev, rpcReq, toolName, args, bundle.PaymentHash, encrypted)
			return
		}
	}

	resultObj, err := s.executeTool(ctx, ev.PubKey.Hex(), toolName, args, settledPaymentHash)
	if err != nil {
		s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"error":   map[string]any{"code": -32000, "message": err.Error()},
		})
		return
	}

	textOut, _ := json.Marshal(resultObj)
	s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, extraTags, map[string]any{
		"jsonrpc": "2.0",
		"id":      rpcReq.ID,
		"result": map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": string(textOut)},
			},
		},
	})
}

func (s *Server) awaitTransparentPaymentAndFulfill(
	ev nostr.Event,
	rpcReq jsonRPCRequest,
	toolName string,
	args map[string]any,
	paymentHash string,
	encrypted bool,
) {
	defer func() {
		<-s.watcherSem
		s.activeWatchers.Delete(ev.PubKey.Hex())
	}()

	pollCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-pollCtx.Done():
			return
		case <-ticker.C:
			st, err := s.l402.CheckOrPollSettlement(pollCtx, paymentHash)
			if err == nil && st.Settled {
				// Atomically consume so this invoice cannot also be redeemed via explicit_gating or HTTP L402
				if s.db != nil {
					tag, cErr := s.db.Exec(pollCtx, `
						UPDATE public.payment_challenges
						SET status = 'consumed', consumed_at = NOW()
						WHERE payment_hash = $1 AND status = 'settled'`, paymentHash)
					if cErr != nil || tag.RowsAffected() == 0 {
						return
					}
				}
				s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, nil, map[string]any{
					"method": "notifications/payment_accepted",
					"params": map[string]any{"payment_hash": paymentHash, "pmi": "bitcoin-lightning-bolt11"},
				})
				resObj, execErr := s.executeTool(pollCtx, ev.PubKey.Hex(), toolName, args, paymentHash)
				if execErr == nil {
					textOut, _ := json.Marshal(resObj)
					s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, nil, map[string]any{
						"jsonrpc": "2.0",
						"id":      rpcReq.ID,
						"result": map[string]any{
							"content": []map[string]any{{"type": "text", "text": string(textOut)}},
						},
					})
				} else {
					s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, nil, map[string]any{
						"jsonrpc": "2.0",
						"id":      rpcReq.ID,
						"error":   map[string]any{"code": -32000, "message": execErr.Error()},
					})
				}
				return
			}
		}
	}
}

func (s *Server) validateToolArgs(ctx context.Context, callerPubkey string, toolName string, args map[string]any) error {
	switch toolName {
	case "get_merchant_profile":
		pk, _ := args["pubkey"].(string)
		if !nostr.IsValid32ByteHex(strings.ToLower(strings.TrimSpace(pk))) {
			return fmt.Errorf("valid 64-char hex pubkey required")
		}
	case "upgrade_merchant_subscription":
		pk, _ := args["pubkey"].(string)
		pk = strings.ToLower(strings.TrimSpace(pk))
		if !nostr.IsValid32ByteHex(pk) {
			return fmt.Errorf("valid 64-char hex pubkey required")
		}
		if callerPubkey != "" && pk != callerPubkey {
			if s.db == nil {
				return fmt.Errorf("caller pubkey must match upgraded merchant pubkey")
			}
			var callerRole string
			_ = s.db.QueryRow(ctx, `SELECT role FROM public.profiles WHERE pubkey = $1`, callerPubkey).Scan(&callerRole)
			if callerRole != "admin" {
				return fmt.Errorf("caller pubkey must match upgraded merchant pubkey")
			}
		}
	}
	return nil
}

func (s *Server) executeTool(ctx context.Context, callerPubkey string, toolName string, args map[string]any, paymentHash string) (any, error) {
	switch toolName {
	case "search_marketplace":
		q, _ := args["query"].(string)
		scope, _ := args["scope"].(string)
		country, _ := args["country"].(string)
		limit := 20
		if lf, ok := args["limit"].(float64); ok && lf > 0 {
			limit = int(lf)
		}
		if limit > 50 {
			limit = 50
		}
		if s.bs == nil {
			return map[string]any{"items": []any{}}, nil
		}
		return s.bs.Search(ctx, brainstorm.SearchRequest{
			Scope:   scope,
			Query:   security.SanitizeSearchQuery(q, 256),
			Country: country,
			Limit:   limit,
		})

	case "get_merchant_profile":
		pk, _ := args["pubkey"].(string)
		pk = strings.ToLower(strings.TrimSpace(pk))
		if !nostr.IsValid32ByteHex(pk) {
			return nil, fmt.Errorf("valid 64-char hex pubkey required")
		}
		if s.db == nil {
			return nil, fmt.Errorf("database unavailable")
		}
		var name, nip05, lud16 *string
		var wot float64
		var ready bool
		err := s.db.QueryRow(ctx, `
			SELECT COALESCE(display_name, name), nip05, lud16, wot_score, merchant_shopping_ready
			FROM public.profiles WHERE pubkey = $1 AND policy_status = 'allowed'`, pk).
			Scan(&name, &nip05, &lud16, &wot, &ready)
		if err != nil {
			return nil, fmt.Errorf("merchant not found")
		}
		return map[string]any{
			"pubkey":                  pk,
			"name":                    name,
			"nip05":                   nip05,
			"lud16":                   lud16,
			"wot_score":               wot,
			"merchant_shopping_ready": ready,
		}, nil

	case "upgrade_merchant_subscription":
		pk, _ := args["pubkey"].(string)
		pk = strings.ToLower(strings.TrimSpace(pk))
		if !nostr.IsValid32ByteHex(pk) {
			return nil, fmt.Errorf("valid 64-char hex pubkey required")
		}
		// Prevent unauthorized pubkey hijacking: caller must match target pubkey (unless admin)
		if callerPubkey != "" && pk != callerPubkey && s.db != nil {
			var callerRole string
			_ = s.db.QueryRow(ctx, `SELECT role FROM public.profiles WHERE pubkey = $1`, callerPubkey).Scan(&callerRole)
			if callerRole != "admin" {
				return nil, fmt.Errorf("caller pubkey must match upgraded merchant pubkey")
			}
		}
		tierName := strings.ToLower(strings.TrimSpace(func() string {
			v, _ := args["tier"].(string)
			return v
		}()))
		if tierName == "" {
			tierName = "pro"
		}
		tierSpec, err := s.rules.GrantSubscriptionEntitlement(ctx, s.db, pk, tierName, "contextvm_cep8", paymentHash)
		if err != nil {
			return nil, err
		}
		return map[string]any{"status": "upgraded", "pubkey": pk, "tier": tierName, "active_listing_cap": tierSpec.ActiveListingCap}, nil

	case "export_wot_dataset":
		minWoT := s.cfg.MinDiscoverWoT
		if mf, ok := args["min_wot"].(float64); ok && mf >= 0 {
			minWoT = mf
		}
		limit := 100
		if lf, ok := args["limit"].(float64); ok && lf > 0 && lf <= 500 {
			limit = int(lf)
		}
		if s.db == nil {
			return []any{}, nil
		}
		rows, err := s.db.Query(ctx, `
			SELECT pubkey, COALESCE(display_name, name, ''), wot_score, wot_rank, merchant_shopping_ready
			FROM public.profiles
			WHERE policy_status = 'allowed' AND wot_score >= $1
			ORDER BY wot_score DESC, merchant_shopping_ready DESC, updated_at DESC
			LIMIT $2`, minWoT, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var list []map[string]any
		for rows.Next() {
			var pk, nm string
			var wot float64
			var rank int
			var ready bool
			if rows.Scan(&pk, &nm, &wot, &rank, &ready) == nil {
				list = append(list, map[string]any{
					"pubkey": pk, "name": nm, "wot_score": wot, "wot_rank": rank, "shopping_ready": ready,
				})
			}
		}
		return map[string]any{"count": len(list), "merchants": list}, nil
	}
	return nil, fmt.Errorf("unimplemented tool")
}

func (s *Server) negotiateSessionMode(ctx context.Context, clientPK string, tags nostr.Tags) (mode string, changed bool, err error) {
	mode = "transparent"
	if s.db != nil {
		_ = s.db.QueryRow(ctx, `SELECT payment_interaction FROM public.contextvm_sessions WHERE client_pubkey = $1`, clientPK).Scan(&mode)
	}

	if pi := tags.Find("payment_interaction"); len(pi) >= 2 {
		reqMode := strings.TrimSpace(pi[1])
		if reqMode != "transparent" && reqMode != "explicit_gating" {
			return "", false, fmt.Errorf("%s", reqMode)
		}
		if reqMode != mode {
			changed = true
			mode = reqMode
		} else if reqMode == "explicit_gating" {
			changed = true
		}
		if s.db != nil {
			_, _ = s.db.Exec(ctx, `
				INSERT INTO public.contextvm_sessions (client_pubkey, payment_interaction, updated_at)
				VALUES ($1, $2, NOW())
				ON CONFLICT (client_pubkey) DO UPDATE SET payment_interaction = EXCLUDED.payment_interaction, updated_at = NOW()`,
				clientPK, mode)
		}
	}
	return mode, changed, nil
}

func (s *Server) consumeExplicitGrantIfSettled(ctx context.Context, clientPK, capability string, minAmountSats int64, invHash string) (string, bool) {
	if s.db == nil {
		return "", false
	}
	var paymentHash, status string
	err := s.db.QueryRow(ctx, `
		SELECT payment_hash, status
		FROM public.payment_challenges
		WHERE payer_pubkey = $1
		  AND invocation_hash = $2
		  AND capability = $3
		  AND amount_sats >= $4
		  AND expires_at > NOW()
		  AND status IN ('pending', 'settled')
		ORDER BY created_at DESC LIMIT 1`, clientPK, invHash, capability, minAmountSats).Scan(&paymentHash, &status)
	if err != nil {
		return "", false
	}
	if status == "pending" && s.l402 != nil {
		st, err := s.l402.CheckOrPollSettlement(ctx, paymentHash)
		if err != nil || !st.Settled {
			return "", false
		}
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE public.payment_challenges
		SET status = 'consumed', consumed_at = NOW()
		WHERE payment_hash = $1
		  AND capability = $2
		  AND amount_sats >= $3
		  AND status = 'settled'`, paymentHash, capability, minAmountSats)
	if err != nil || tag.RowsAffected() != 1 {
		return "", false
	}
	return paymentHash, true
}

func (s *Server) sendResponse(recipient nostr.PubKey, requestEventID string, encrypt bool, extraTags nostr.Tags, payload map[string]any) {
	if s.broadcastFn == nil || !s.hasKey {
		return
	}
	rawBytes, _ := json.Marshal(payload)
	content := string(rawBytes)
	if encrypt {
		convKey, err := nip44.GenerateConversationKey(recipient, s.serverSK)
		if err != nil {
			return
		}
		enc, err := nip44.Encrypt(content, convKey)
		if err != nil {
			return
		}
		content = enc
	}

	tags := nostr.Tags{
		{"p", recipient.Hex()},
		{"e", requestEventID},
	}
	tags = append(tags, extraTags...)

	respEv := nostr.Event{
		PubKey:    s.serverPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCtxVMEphemeral,
		Tags:      tags,
		Content:   content,
	}
	if respEv.Sign(s.serverSK) == nil {
		s.broadcastFn(respEv)
	}
}

func hashInvocation(toolName string, args map[string]any) string {
	canon, _ := json.Marshal(map[string]any{"name": toolName, "arguments": args})
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}
