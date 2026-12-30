package contextvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
)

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
			reqTier = "artisan"
		}
		tSpec, ok := s.rules.Tier(reqTier)
		policy, configured := s.rules.Capability("subscription:" + reqTier)
		if !ok || tSpec.PriceSats <= 0 || tSpec.DurationDays <= 0 || (configured && !policy.Enabled) {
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
		return s.bs.SearchAs(ctx, callerPubkey, brainstorm.SearchRequest{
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
			tierName = "artisan"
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

func hashInvocation(toolName string, args map[string]any) string {
	canon, _ := json.Marshal(map[string]any{"name": toolName, "arguments": args})
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}
