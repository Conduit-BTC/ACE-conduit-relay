package contextvm

import (
	"context"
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
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/payments"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
	"github.com/jackc/pgx/v5/pgxpool"
)

const MCPProtocolVersion = "2025-07-02"
const maxCtxVMContentBytes = 128 * 1024
const maxTransparentWatchers = 32

type ToolSpec struct {
	appOnly       bool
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
	artisanPrice := s.cfg.ArtisanTierPriceSats
	wotPrice := s.cfg.WoTExportPriceSats
	if s.rules != nil {
		if t, ok := s.rules.Tier("artisan"); ok && t.PriceSats > 0 {
			artisanPrice = t.PriceSats
		} else if c, ok := s.rules.Capability("subscription:artisan"); ok && c.PriceSats > 0 {
			artisanPrice = c.PriceSats
		}
	}

	tools := []ToolSpec{
		{
			Name:          "search_marketplace",
			Description:   "Search WoT-ranked NIP-99 products, merchants, and event markets on ACE Relay",
			PriceSats:     2,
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
			Name:          "get_merchant_profile",
			CapabilityKey: "merchant:profile_enriched",
			Description:   "Fetch enriched Conduit merchant profile, shopping readiness, and Brainstorm WoT score",
			PriceSats:     5,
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
			Description:   "Purchase relay access via CEP-8. The tier determines the invoice. Omitting tier selects Artisan.",
			PriceSats:     artisanPrice,
			CapabilityKey: "subscription:artisan",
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
			Description:   "Per-request bulk export of reconciled Conduit merchant WoT rankings and readiness scores",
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
	available := tools[:0]
	for _, tool := range tools {
		if rules.IsApplicationCapability(tool.CapabilityKey) {
			pol := s.rules.ApplicationPolicy(tool.CapabilityKey, tool.PriceSats)
			if !pol.Enabled {
				continue
			}
			tool.PriceSats = pol.PriceSats
			tool.appOnly = pol.AccessMode == rules.AccessAppOnly
		}
		available = append(available, tool)
	}
	return available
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
