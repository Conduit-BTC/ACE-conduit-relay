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
	"github.com/conduit-market/newrelay/internal/config"
	"github.com/conduit-market/newrelay/internal/domain"
	"github.com/conduit-market/newrelay/internal/payments"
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
		ProTierPriceSats:           21000,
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
}
