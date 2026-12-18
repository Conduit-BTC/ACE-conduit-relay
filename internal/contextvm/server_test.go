package contextvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/payments"
)

type stubLN struct {
	preimageHex string
	hashHex     string
}

func newStubLN() *stubLN {
	pre := make([]byte, 32)
	for i := range pre {
		pre[i] = byte(0x42 + i)
	}
	sum := sha256.Sum256(pre)
	return &stubLN{
		preimageHex: hex.EncodeToString(pre),
		hashHex:     hex.EncodeToString(sum[:]),
	}
}

func (s *stubLN) ProviderName() string { return "nwc" }
func (s *stubLN) CreateInvoice(_ context.Context, _ int64, _ string, exp int) (*payments.InvoiceResult, error) {
	return &payments.InvoiceResult{Bolt11: "lnbc100n1pctxvm", PaymentHash: s.hashHex, ExpiresAt: time.Now().Unix() + int64(exp)}, nil
}
func (s *stubLN) LookupInvoice(_ context.Context, h string) (*payments.InvoiceStatus, error) {
	return &payments.InvoiceStatus{Settled: true, Preimage: s.preimageHex, AmountSats: 10, PaymentHash: h}, nil
}

func TestCEP6AnnouncementsAndCEP8ExplicitGating(t *testing.T) {
	serverSK := nostr.Generate()
	serverPK := nostr.GetPublicKey(serverSK)
	clientSK := nostr.Generate()
	clientPK := nostr.GetPublicKey(clientSK)

	cfg := &config.Config{
		RelayName:                  "Conduit Relay",
		RelayDescription:           "Test ContextVM",
		RelayServiceURL:            "wss://relay.conduit.market",
		RelayPubkey:                serverPK.Hex(),
		RelayPrivkey:               serverSK.Hex(),
		ArtisanTierPriceSats:       11111,
		WoTExportPriceSats:         10,
		L402SecretKey:              "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
		L402InvoiceTTL:             10 * time.Minute,
		ContextVMEnabled:           true,
		ContextVMSupportEncryption: true,
	}

	ln := newStubLN()
	l402 := payments.NewL402Service(cfg, nil, ln)
	srv := NewServer(cfg, nil, nil, l402)

	// Verify CEP-6 11316 & 11317 announcements
	srvEv, toolsEv, err := srv.BuildAnnouncementEvents()
	if err != nil {
		t.Fatalf("BuildAnnouncementEvents error: %v", err)
	}
	if srvEv.Kind != domain.KindCtxVMServer || !srvEv.VerifySignature() {
		t.Fatalf("invalid 11316 server announcement")
	}
	if toolsEv.Kind != domain.KindCtxVMToolsList || !toolsEv.VerifySignature() {
		t.Fatalf("invalid 11317 tools list announcement")
	}
	if capTag := toolsEv.Tags.Find("cap"); len(capTag) < 4 {
		t.Fatalf("expected CEP-8 cap tags on 11317 tools list")
	}

	// Capture server responses over NIP-44 encrypted kind:25910
	var captured []nostr.Event
	srv.SetBroadcaster(func(ev nostr.Event) {
		captured = append(captured, ev)
	})

	convKey, _ := nip44.GenerateConversationKey(serverPK, clientSK)
	reqJSON, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "export_wot_dataset",
			"arguments": map[string]any{"limit": 10},
		},
	})
	encReq, _ := nip44.Encrypt(string(reqJSON), convKey)

	callEv := nostr.Event{
		PubKey:    clientPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCtxVMEphemeral,
		Tags: nostr.Tags{
			{"p", serverPK.Hex()},
			{"payment_interaction", "explicit_gating"},
		},
		Content: encReq,
	}
	_ = callEv.Sign(clientSK)

	srv.HandleIncomingEvent(context.Background(), callEv)
	if len(captured) != 1 {
		t.Fatalf("expected 1 response event, got %d", len(captured))
	}

	decResp, err := nip44.Decrypt(captured[0].Content, convKey)
	if err != nil {
		t.Fatalf("failed to decrypt server NIP-44 response: %v", err)
	}
	var rpcResp map[string]any
	_ = json.Unmarshal([]byte(decResp), &rpcResp)
	errObj, _ := rpcResp["error"].(map[string]any)
	if errObj == nil || int(errObj["code"].(float64)) != -32002 {
		t.Fatalf("expected CEP-8 explicit_gating -32002 Payment Required error, got %s", decResp)
	}

	// Paid upgrade_merchant_subscription with mismatched target pubkey MUST fail with -32602 BEFORE burning L402 direct_payment token
	upBundle, err := l402.MintChallenge(context.Background(), "contextvm_cep8", "tool:upgrade_merchant_subscription", 11111, clientPK.Hex(), "", "")
	if err != nil {
		t.Fatalf("mint upgrade challenge failed: %v", err)
	}
	upToken := upBundle.MacaroonB64 + ":" + ln.preimageHex
	otherPK := nostr.GetPublicKey(nostr.Generate()).Hex()

	captured = nil
	badUpJSON, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "upgrade_merchant_subscription",
			"arguments": map[string]any{"pubkey": otherPK},
		},
	})
	badUpEnc, _ := nip44.Encrypt(string(badUpJSON), convKey)
	badUpEv := nostr.Event{
		PubKey:    clientPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCtxVMEphemeral,
		Tags: nostr.Tags{
			{"p", serverPK.Hex()},
			{"direct_payment", "l402", upToken},
		},
		Content: badUpEnc,
	}
	_ = badUpEv.Sign(clientSK)
	srv.HandleIncomingEvent(context.Background(), badUpEv)
	if len(captured) != 1 {
		t.Fatalf("expected error response on mismatched upgrade pubkey, got %d", len(captured))
	}
	badDec, _ := nip44.Decrypt(captured[0].Content, convKey)
	var badRPC map[string]any
	_ = json.Unmarshal([]byte(badDec), &badRPC)
	badErr, _ := badRPC["error"].(map[string]any)
	if badErr == nil || int(badErr["code"].(float64)) != -32602 {
		t.Fatalf("expected -32602 Invalid params before payment consumption, got %s", badDec)
	}

	// Because argument validation ran BEFORE L402 consumption, upToken MUST still succeed for clientPK!
	captured = nil
	goodUpJSON, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "upgrade_merchant_subscription",
			"arguments": map[string]any{"pubkey": clientPK.Hex()},
		},
	})
	goodUpEnc, _ := nip44.Encrypt(string(goodUpJSON), convKey)
	goodUpEv := nostr.Event{
		PubKey:    clientPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCtxVMEphemeral,
		Tags: nostr.Tags{
			{"p", serverPK.Hex()},
			{"direct_payment", "l402", upToken},
		},
		Content: goodUpEnc,
	}
	_ = goodUpEv.Sign(clientSK)
	srv.HandleIncomingEvent(context.Background(), goodUpEv)
	if len(captured) != 1 {
		t.Fatalf("expected upgrade success response, got %d", len(captured))
	}
	goodDec, _ := nip44.Decrypt(captured[0].Content, convKey)
	if _, hasErr := func() (any, bool) {
		var m map[string]any
		_ = json.Unmarshal([]byte(goodDec), &m)
		v, ok := m["error"]
		return v, ok
	}(); hasErr {
		t.Fatalf("expected unburned L402 token to succeed for rightful clientPK, got %s", goodDec)
	}
}

func TestFeedWaiverIsLimitedToSignedApplicationCalls(t *testing.T) {
	serverSK, appSK, otherSK := nostr.Generate(), nostr.Generate(), nostr.Generate()
	cfg := &config.Config{RelayPrivkey: serverSK.Hex(), ContextVMEnabled: true, WoTExportPriceSats: 10, ArtisanTierPriceSats: 11111, FeedAppPubkeys: []string{appSK.Public().Hex()}}
	// No payment backend. Only a waived call can return the dataset.
	srv := NewServer(cfg, nil, nil, nil)
	call := func(sk nostr.SecretKey, tool string, id int) map[string]any {
		t.Helper()
		var reply map[string]any
		srv.SetBroadcaster(func(ev nostr.Event) {
			if err := json.Unmarshal([]byte(ev.Content), &reply); err != nil {
				t.Fatal(err)
			}
		})
		msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "tools/call", "id": id, "params": map[string]any{"name": tool, "arguments": map[string]any{"pubkey": sk.Public().Hex()}}})
		ev := nostr.Event{Kind: domain.KindCtxVMEphemeral, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", serverSK.Public().Hex()}}, Content: string(msg)}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		srv.HandleIncomingEvent(t.Context(), ev)
		if reply == nil {
			t.Fatal("missing response")
		}
		return reply
	}
	if reply := call(appSK, "export_wot_dataset", 1); reply["result"] == nil {
		t.Fatal(reply)
	}
	if reply := call(otherSK, "export_wot_dataset", 2); reply["error"] == nil {
		t.Fatal(reply)
	}
	if reply := call(appSK, "upgrade_merchant_subscription", 3); reply["error"] == nil {
		t.Fatal("app waiver paid for a subscription")
	}
	if err := srv.rules.LoadFromJSON([]byte(`{"capabilities":{"wot:export":{"enabled":false,"access_mode":"app_or_l402","price_sats":10}}}`), "test"); err != nil {
		t.Fatal(err)
	}
	if reply := call(appSK, "export_wot_dataset", 4); reply["error"] == nil {
		t.Fatal("disabled tool available")
	}
}

func TestSubscriptionTierQuotes(t *testing.T) {
	server, buyer := nostr.Generate(), nostr.Generate()
	cfg := &config.Config{RelayPrivkey: server.Hex(), ContextVMEnabled: true, ContextVMRateLimitPerMin: 120,
		L402SecretKey:  "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
		L402InvoiceTTL: time.Minute, MonetizationRulesPath: "../../config/monetization_rules.json"}
	for tier, sats := range map[string]int{"craftsman": 4200, "artisan": 11111, "guildmaster": 21000, "patron": 42000, "journeyman": 0, "explorer": 0, "pioneer": 0, "pioneer_plus": 0, "renaissance": 0} {
		t.Run(tier, func(t *testing.T) {
			srv := NewServer(cfg, nil, nil, payments.NewL402Service(cfg, nil, newStubLN()))
			var reply struct {
				Error struct {
					Code int
					Data struct {
						Amount int `json:"amount_sats"`
					}
				}
			}
			srv.SetBroadcaster(func(ev nostr.Event) {
				if err := json.Unmarshal([]byte(ev.Content), &reply); err != nil {
					t.Fatal(err)
				}
			})
			msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
				"name": "upgrade_merchant_subscription", "arguments": map[string]any{"pubkey": buyer.Public().Hex(), "tier": tier}}})
			ev := nostr.Event{Kind: domain.KindCtxVMEphemeral, CreatedAt: nostr.Now(), Content: string(msg), Tags: nostr.Tags{{"p", server.Public().Hex()}, {"payment_interaction", "explicit_gating"}}}
			if err := ev.Sign(buyer); err != nil {
				t.Fatal(err)
			}
			srv.HandleIncomingEvent(t.Context(), ev)
			want := -32002
			if sats == 0 {
				want = -32602
			}
			if reply.Error.Code != want || reply.Error.Data.Amount != sats {
				t.Fatalf("unexpected quote: %+v", reply)
			}
		})
	}
}
