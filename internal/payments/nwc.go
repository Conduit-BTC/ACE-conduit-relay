package payments

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip04"
	"fiatjaf.com/nostr/nip44"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

// NWCProvider implements NIP-47 Nostr Wallet Connect (`make_invoice` and `lookup_invoice`)
// supporting both NIP-44 v2 (`nip44_v2`) and NIP-04 (`nip04`) wallet encryption.
type NWCProvider struct {
	WalletPubkey nostr.PubKey
	ClientSecret nostr.SecretKey
	ClientPubkey nostr.PubKey
	Relays       []string
}

func NewNWCProvider(nwcURI string) (*NWCProvider, error) {
	u, err := url.Parse(strings.TrimSpace(nwcURI))
	if err != nil {
		return nil, fmt.Errorf("invalid NWC_URI: %w", err)
	}
	if u.Scheme != "nostr+walletconnect" {
		return nil, fmt.Errorf("NWC_URI must start with nostr+walletconnect://")
	}

	walletHex := u.Host
	if walletHex == "" {
		walletHex = strings.TrimPrefix(u.Opaque, "//")
	}
	walletPK, err := nostr.PubKeyFromHex(walletHex)
	if err != nil {
		return nil, fmt.Errorf("invalid wallet pubkey in NWC_URI: %w", err)
	}

	secretHex := u.Query().Get("secret")
	clientSK, err := nostr.SecretKeyFromHex(secretHex)
	if err != nil {
		return nil, fmt.Errorf("invalid secret in NWC_URI: %w", err)
	}

	relays := u.Query()["relay"]
	if len(relays) == 0 {
		return nil, fmt.Errorf("NWC_URI missing ?relay= parameter")
	}

	return &NWCProvider{
		WalletPubkey: walletPK,
		ClientSecret: clientSK,
		ClientPubkey: nostr.GetPublicKey(clientSK),
		Relays:       relays,
	}, nil
}

func (n *NWCProvider) ProviderName() string { return "nwc" }

func (n *NWCProvider) CreateInvoice(ctx context.Context, amountSats int64, memo string, expirySec int) (*InvoiceResult, error) {
	if expirySec <= 0 {
		expirySec = 900
	}
	reqBody := map[string]any{
		"method": "make_invoice",
		"params": map[string]any{
			"amount":      amountSats * 1000, // NIP-47 uses millisatoshis
			"description": memo,
			"expiry":      expirySec,
		},
	}

	respMap, err := n.rpc(ctx, reqBody)
	if err != nil {
		return nil, err
	}

	result, _ := respMap["result"].(map[string]any)
	if result == nil {
		return nil, fmt.Errorf("NWC make_invoice returned empty result")
	}
	invoice, _ := result["invoice"].(string)
	paymentHash := strings.ToLower(strings.TrimSpace(strFromMap(result, "payment_hash")))
	if invoice == "" || !nostr.IsValid32ByteHex(paymentHash) {
		return nil, fmt.Errorf("NWC make_invoice missing invoice or valid 64-hex payment_hash")
	}

	return &InvoiceResult{
		Bolt11:      invoice,
		PaymentHash: paymentHash,
		ExpiresAt:   time.Now().Unix() + int64(expirySec),
	}, nil
}

func (n *NWCProvider) LookupInvoice(ctx context.Context, paymentHash string) (*InvoiceStatus, error) {
	hashLower := strings.ToLower(strings.TrimSpace(paymentHash))
	if !nostr.IsValid32ByteHex(hashLower) {
		return nil, fmt.Errorf("invalid 64-hex payment_hash")
	}
	reqBody := map[string]any{
		"method": "lookup_invoice",
		"params": map[string]any{
			"payment_hash": hashLower,
		},
	}

	respMap, err := n.rpc(ctx, reqBody)
	if err != nil {
		return nil, err
	}

	result, _ := respMap["result"].(map[string]any)
	if result == nil {
		return nil, fmt.Errorf("NWC lookup_invoice returned empty result")
	}

	var settled bool
	if settledAt, ok := result["settled_at"].(float64); ok && settledAt > 0 {
		settled = true
	}
	if state, ok := result["state"].(string); ok && strings.EqualFold(state, "settled") {
		settled = true
	}
	preimage := strings.ToLower(strings.TrimSpace(strFromMap(result, "preimage")))
	if preimage != "" && !VerifyPreimageMatchesHash(preimage, hashLower) {
		return nil, fmt.Errorf("NWC wallet returned invalid preimage for payment_hash")
	}
	amtMsat, _ := result["amount"].(float64)

	return &InvoiceStatus{
		Settled:     settled,
		Preimage:    preimage,
		AmountSats:  int64(amtMsat) / 1000,
		PaymentHash: hashLower,
	}, nil
}

func authenticateNWCRelay(ctx context.Context, relay *nostr.Relay, clientSK nostr.SecretKey) error {
	signFn := func(_ context.Context, authEv *nostr.Event) error {
		return authEv.Sign(clientSK)
	}
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		if err := relay.Auth(ctx, signFn); err == nil {
			return nil
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(30 * time.Millisecond):
		}
	}
	return lastErr
}

func (n *NWCProvider) rpc(ctx context.Context, payload map[string]any) (map[string]any, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var relay *nostr.Relay
	var err error
	for _, rURL := range n.Relays {
		relay, err = nostr.RelayConnect(rpcCtx, rURL, nostr.RelayOptions{})
		if err == nil {
			break
		}
	}
	if relay == nil {
		return nil, fmt.Errorf("connect NWC relay failed: %w", err)
	}
	defer relay.Close()

	plainBytes, _ := json.Marshal(payload)

	// Encrypt with NIP-44 v2 (preferred modern NIP-47 standard)
	convKey, err := nip44.GenerateConversationKey(n.WalletPubkey, n.ClientSecret)
	if err != nil {
		return nil, fmt.Errorf("nip44 conversation key: %w", err)
	}
	ciphertext, err := nip44.Encrypt(string(plainBytes), convKey)
	if err != nil {
		return nil, fmt.Errorf("nip44 encrypt: %w", err)
	}

	reqEv := nostr.Event{
		PubKey:    n.ClientPubkey,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP47Request,
		Tags: nostr.Tags{
			{"p", n.WalletPubkey.Hex()},
			{"encryption", "nip44_v2"},
		},
		Content: ciphertext,
	}
	if err := reqEv.Sign(n.ClientSecret); err != nil {
		return nil, fmt.Errorf("sign NWC request: %w", err)
	}

	respFilter := nostr.Filter{
		Kinds:   []nostr.Kind{domain.KindNIP47Response},
		Authors: []nostr.PubKey{n.WalletPubkey},
		Tags: nostr.TagMap{
			"p": []string{n.ClientPubkey.Hex()},
			"e": []string{reqEv.ID.Hex()},
		},
		Limit: 1,
	}

	sub, err := relay.Subscribe(rpcCtx, respFilter, nostr.SubscriptionOptions{})
	if err != nil {
		return nil, fmt.Errorf("subscribe NWC response: %w", err)
	}

	// Wait for EOSE or NIP-42 auth-required CLOSED before publishing request so relays that
	// gate kind:23195 behind participant NIP-42 auth (such as ACE in giftwrap/writes/all mode)
	// complete authentication cleanly before the wallet replies.
	needReSub := false
	select {
	case <-rpcCtx.Done():
		sub.Unsub()
		return nil, fmt.Errorf("NWC subscription timed out")
	case <-sub.EndOfStoredEvents:
	case reason := <-sub.ClosedReason:
		sub.Unsub()
		if !strings.Contains(strings.ToLower(reason), "auth-required") {
			return nil, fmt.Errorf("NWC subscription closed by relay: %s", reason)
		}
		if authErr := authenticateNWCRelay(rpcCtx, relay, n.ClientSecret); authErr != nil {
			return nil, fmt.Errorf("NWC relay NIP-42 auth failed: %w", authErr)
		}
		needReSub = true
	}

	if needReSub {
		sub, err = relay.Subscribe(rpcCtx, respFilter, nostr.SubscriptionOptions{})
		if err != nil {
			return nil, fmt.Errorf("resubscribe NWC response after NIP-42 auth: %w", err)
		}
		select {
		case <-rpcCtx.Done():
			sub.Unsub()
			return nil, fmt.Errorf("NWC authenticated subscription timed out")
		case <-sub.EndOfStoredEvents:
		case reason := <-sub.ClosedReason:
			sub.Unsub()
			return nil, fmt.Errorf("NWC authenticated subscription closed: %s", reason)
		}
	}
	defer sub.Unsub()

	if err := relay.Publish(rpcCtx, reqEv); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "auth-required") {
			if authErr := authenticateNWCRelay(rpcCtx, relay, n.ClientSecret); authErr != nil {
				return nil, fmt.Errorf("NWC publish NIP-42 auth failed: %w", authErr)
			}
			err = relay.Publish(rpcCtx, reqEv)
		}
		if err != nil {
			return nil, fmt.Errorf("publish NWC request: %w", err)
		}
	}

	select {
	case <-rpcCtx.Done():
		return nil, fmt.Errorf("NWC wallet response timed out")
	case reason := <-sub.ClosedReason:
		return nil, fmt.Errorf("NWC subscription closed before response: %s", reason)
	case respEv, ok := <-sub.Events:
		if !ok {
			return nil, fmt.Errorf("NWC subscription closed without response")
		}
		if !respEv.CheckID() || !respEv.VerifySignature() || respEv.PubKey != n.WalletPubkey {
			return nil, fmt.Errorf("NWC response failed cryptographic signature or wallet pubkey check")
		}
		decrypted, err := n.decryptNWC(respEv)
		if err != nil {
			return nil, err
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(decrypted), &out); err != nil {
			return nil, fmt.Errorf("invalid NWC response json: %w", err)
		}
		if errObj, ok := out["error"].(map[string]any); ok && errObj != nil {
			msg, _ := errObj["message"].(string)
			code, _ := errObj["code"].(string)
			return nil, fmt.Errorf("NWC wallet error (%s): %s", code, msg)
		}
		return out, nil
	}
}

func (n *NWCProvider) decryptNWC(ev nostr.Event) (string, error) {
	encTag := ev.Tags.Find("encryption")
	if (len(encTag) >= 2 && strings.Contains(encTag[1], "nip04")) || strings.Contains(ev.Content, "?iv=") {
		shared, err := nip04.ComputeSharedSecret(n.WalletPubkey, n.ClientSecret)
		if err != nil {
			return "", err
		}
		return nip04.Decrypt(ev.Content, shared)
	}
	convKey, err := nip44.GenerateConversationKey(n.WalletPubkey, n.ClientSecret)
	if err != nil {
		return "", err
	}
	return nip44.Decrypt(ev.Content, convKey)
}

func strFromMap(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}
