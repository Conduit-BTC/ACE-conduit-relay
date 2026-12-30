package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip44"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/payments"
)

func TestKhatruNIP42ModesAndAntiSpamGuards(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	relaySK := nostr.Generate()
	relayPK := nostr.GetPublicKey(relaySK)
	userSK := nostr.Generate()
	userPK := nostr.GetPublicKey(userSK)

	// 1. Test NIP42_AUTH_ENABLED=true + NIP42_AUTH_MODE="writes" + anti-spam kind/tag rejection
	cfgWrites := &config.Config{
		RelayName:              "ACE Relay Test",
		RelayPubkey:            relayPK.Hex(),
		NIP42AuthEnabled:       true,
		NIP42AuthMode:          "writes",
		MinGiftWrapPoWBits:     8,
		MaxEventTags:           10,
		WSConnRateLimitPerMin:  60,
		WSEventRateLimitPerMin: 60,
	}
	memStore := &PostgresStore{} // db == nil exercises pure write-gate policies before storage
	rl := NewKhatruRelay(cfgWrites, nil, memStore, nil, nil)
	rl.StoreEvent = func(context.Context, nostr.Event) error { return nil }
	rl.ReplaceEvent = func(context.Context, nostr.Event) error { return nil }

	ts := httptest.NewServer(rl)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	rl.ServiceURL = wsURL

	client, err := nostr.RelayConnect(ctx, wsURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatalf("connect failed: %v", err)
	}
	defer client.Close()

	// Wait briefly for proactive OnConnect AUTH challenge to arrive
	time.Sleep(80 * time.Millisecond)

	// (a) Spam kind:1 social note MUST be rejected by marketplace kind allowlist
	spamNote := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      1,
		Content:   "buy crypto spam",
	}
	_ = spamNote.Sign(userSK)
	if err := client.Publish(ctx, spamNote); err == nil {
		t.Fatalf("expected kind:1 spam note to be rejected by ACE Relay kind allowlist")
	}

	// (b) Unauthenticated kind:0 profile write MUST be rejected when NIP42_AUTH_MODE="writes"
	profEv := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProfile,
		Content:   `{"name":"alice"}`,
	}
	_ = profEv.Sign(userSK)
	if err := client.Publish(ctx, profEv); err == nil {
		t.Fatalf("expected unauthenticated write to fail when NIP42_AUTH_MODE=writes")
	}

	// (c) Complete NIP-42 AUTH over WebSocket -> now kind:0 write succeeds!
	if err := client.Auth(ctx, func(_ context.Context, authEv *nostr.Event) error {
		return authEv.Sign(userSK)
	}); err != nil {
		t.Fatalf("NIP-42 WebSocket Auth failed: %v", err)
	}
	if err := client.Publish(ctx, profEv); err != nil {
		t.Fatalf("expected NIP-42 authenticated kind:0 write to succeed, got %v", err)
	}

	// (d) Rogue ContextVM announcement (kind:11316) from non-relay pubkey MUST be rejected
	rogueCtxVM := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCtxVMServer,
		Content:   `{}`,
	}
	_ = rogueCtxVM.Sign(userSK)
	if err := client.Publish(ctx, rogueCtxVM); err == nil {
		t.Fatalf("expected spoofed kind:11316 announcement from non-relay pubkey to be rejected")
	}

	// (e) Excessive tags (> MaxEventTags=10) MUST be rejected
	manyTags := make(nostr.Tags, 15)
	for i := range manyTags {
		manyTags[i] = nostr.Tag{"t", "spam"}
	}
	tagFloodEv := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProfile,
		Tags:      manyTags,
		Content:   `{"name":"flood"}`,
	}
	_ = tagFloodEv.Sign(userSK)
	if err := client.Publish(ctx, tagFloodEv); err == nil {
		t.Fatalf("expected event exceeding MaxEventTags to be rejected")
	}

	// 2. Test NIP42_AUTH_ENABLED=false (.env off switch) allows writes without NIP-42 AUTH
	cfgOff := &config.Config{
		RelayName:              "ACE Relay NIP42 Off",
		NIP42AuthEnabled:       false,
		NIP42AuthMode:          "off",
		MaxEventTags:           50,
		WSConnRateLimitPerMin:  60,
		WSEventRateLimitPerMin: 60,
	}
	rlOff := NewKhatruRelay(cfgOff, nil, memStore, nil, nil)
	rlOff.StoreEvent = func(context.Context, nostr.Event) error { return nil }
	rlOff.ReplaceEvent = func(context.Context, nostr.Event) error { return nil }
	tsOff := httptest.NewServer(rlOff)
	defer tsOff.Close()

	clientOff, err := nostr.RelayConnect(ctx, "ws"+strings.TrimPrefix(tsOff.URL, "http"), nostr.RelayOptions{})
	if err != nil {
		t.Fatalf("connect off-relay failed: %v", err)
	}
	defer clientOff.Close()

	if err := clientOff.Publish(ctx, profEv); err != nil {
		t.Fatalf("expected write without NIP-42 AUTH to succeed when NIP42_AUTH_ENABLED=false, got %v", err)
	}

	// 3. Cross-author kind:5 `a`-tag deletion and malformed kind:0 JSON must be rejected before storage
	victimPK := nostr.GetPublicKey(nostr.Generate())
	crossDel := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindDeletion,
		Tags:      nostr.Tags{{"a", "30402:" + victimPK.Hex() + ":mug"}},
	}
	_ = crossDel.Sign(userSK)
	if err := clientOff.Publish(ctx, crossDel); err == nil {
		t.Fatalf("SECURITY FAILURE: cross-author kind:5 a-tag deletion was accepted")
	}

	badProf := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProfile,
		Content:   `{not-valid-json`,
	}
	_ = badProf.Sign(userSK)
	if err := clientOff.Publish(ctx, badProf); err == nil {
		t.Fatalf("expected malformed kind:0 JSON to be rejected")
	}

	// 3b. Conduit merchant kinds (kind:30078 app data, kind:30406 weight-table policy with >16 countries & >4KB JSON, kind:30402 listing) must be accepted
	appDataEv := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindAppData,
		Tags:      nostr.Tags{{"d", "conduit/shopper-presets"}},
		Content:   `{"presets":[]}`,
	}
	_ = appDataEv.Sign(userSK)
	if err := clientOff.Publish(ctx, appDataEv); err != nil {
		t.Fatalf("expected kind:30078 app data to be accepted, got %v", err)
	}

	countryTag := nostr.Tag{"country"}
	for i := 0; i < 20; i++ {
		countryTag = append(countryTag, string([]byte{'A' + byte(i/26), 'A' + byte(i%26)}))
	}
	bigPolicyJSON := `{"version":2,"currency":"SATS","pad":"` + strings.Repeat("x", 5000) + `"}`
	policyEv := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindShippingOption,
		Tags: nostr.Tags{
			{"d", "conduit-shipping-policy"},
			{"title", "Global shipping"},
			countryTag,
			{"service", "standard"},
			{"conduit_shipping_policy", "2", bigPolicyJSON},
		},
		Content: "Weight-table shipping policy",
	}
	_ = policyEv.Sign(userSK)
	if err := clientOff.Publish(ctx, policyEv); err != nil {
		t.Fatalf("expected core-commerce kind:30406 weight-table shipping policy to be accepted, got %v", err)
	}

	listingEv := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProductListing,
		Tags: nostr.Tags{
			{"d", "demo-mug"},
			{"title", "Demo Mug"},
			{"price", "21000", "SATS"},
			{"type", "simple", "physical"},
			{"checkout_public_zaps", "true"},
			{"checkout_zap_message_policy", "generic_only"},
			{"summary", "A plain white mug."},
			{"stock", "10"},
			{"weight", "350", "g"},
			{"shipping_option", "30406:" + userPK.Hex() + ":conduit-shipping-policy"},
			{"image", "https://example.com/mug.jpg"},
			{"t", "mug"},
		},
		Content: "A plain white mug.",
	}
	_ = listingEv.Sign(userSK)
	if err := clientOff.Publish(ctx, listingEv); err != nil {
		t.Fatalf("expected core-commerce kind:30402 product listing to be accepted, got %v", err)
	}

	// 3c. All additional signed Conduit kinds from kinds-in-conduit (plus NIP-47 13194/23195) must be accepted when validly signed
	extraConduitKinds := []nostr.Kind{
		domain.KindLegacyDM,
		domain.KindSeal,
		domain.KindChatMessage,
		domain.KindFileMessage,
		domain.KindOrderMessage,
		domain.KindPaymentReceipt,
		domain.KindZapRequest,
		domain.KindNIP47Info,
		domain.KindAppRecommendation,
		domain.KindAppHandler,
	}
	for _, k := range extraConduitKinds {
		tags := nostr.Tags{{"p", victimPK.Hex()}}
		if k >= 30000 && k < 40000 {
			tags = append(tags, nostr.Tag{"d", "conduit-test"})
		}
		ev := nostr.Event{
			PubKey:    userPK,
			CreatedAt: nostr.Now(),
			Kind:      k,
			Tags:      tags,
			Content:   "signed conduit test payload",
		}
		_ = ev.Sign(userSK)
		if err := clientOff.Publish(ctx, ev); err != nil {
			t.Fatalf("expected signed Conduit kind:%d to be accepted, got %v", k, err)
		}
	}

	// Ephemeral private kinds can never be delivered with NIP-42 disabled, so publishing them MUST fail
	for _, k := range []nostr.Kind{domain.KindNIP47Request, domain.KindNIP47Response, domain.KindNIP46Bunker} {
		ev := nostr.Event{
			PubKey:    userPK,
			CreatedAt: nostr.Now(),
			Kind:      k,
			Tags:      nostr.Tags{{"p", victimPK.Hex()}},
			Content:   "encrypted-private-payload",
		}
		_ = ev.Sign(userSK)
		if err := clientOff.Publish(ctx, ev); err == nil {
			t.Fatalf("expected undeliverable ephemeral private kind:%d to be rejected with NIP-42 disabled", k)
		}
	}

	// NIP-42 kind:22242 and Blossom HTTP auth kind:24242 MUST be rejected via EVENT and never broadcast
	for _, credKind := range []nostr.Kind{domain.KindRelayAuth, domain.KindBlossomAuth} {
		credEv := nostr.Event{
			PubKey:    userPK,
			CreatedAt: nostr.Now(),
			Kind:      credKind,
			Tags:      nostr.Tags{{"t", "upload"}, {"expiration", "9999999999"}},
		}
		_ = credEv.Sign(userSK)
		if err := clientOff.Publish(ctx, credEv); err == nil {
			t.Fatalf("expected auth credential kind:%d published as EVENT to be rejected", credKind)
		}
		if !rlOff.PreventBroadcast(&khatru.WebSocket{}, nostr.Filter{Kinds: []nostr.Kind{credKind}}, credEv) {
			t.Fatalf("expected PreventBroadcast to unconditionally block auth credential kind:%d", credKind)
		}
	}

	// Unsigned event must be rejected even for an allowed kind
	unsignedEv := nostr.Event{
		PubKey:    userPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindOrderMessage,
		Content:   "unsigned rumor",
	}
	unsignedEv.ID = unsignedEv.GetID()
	if err := clientOff.Publish(ctx, unsignedEv); err == nil {
		t.Fatalf("expected unsigned kind:16 event to be rejected")
	}

	// 3d. With NIP-42 disabled, private kinds (NWC, DMs, gift wraps) MUST NOT be readable or broadcast to anyone
	walletSK := nostr.Generate()
	walletPK := nostr.GetPublicKey(walletSK)
	for _, privKind := range []nostr.Kind{domain.KindGiftWrap, domain.KindLegacyDM, domain.KindNIP47Request, domain.KindNIP47Response, domain.KindNIP46Bunker} {
		offSub, err := clientOff.Subscribe(ctx, nostr.Filter{
			Kinds: []nostr.Kind{privKind},
			Tags:  nostr.TagMap{"p": []string{userPK.Hex()}},
		}, nostr.SubscriptionOptions{})
		if err == nil {
			select {
			case <-offSub.ClosedReason:
			case <-offSub.EndOfStoredEvents:
				t.Fatalf("SECURITY FAILURE: private kind:%d subscription allowed with NIP-42 disabled", privKind)
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for private kind:%d rejection with NIP-42 disabled", privKind)
			}
			offSub.Unsub()
		}
		privEv := nostr.Event{
			PubKey:    walletPK,
			CreatedAt: nostr.Now(),
			Kind:      privKind,
			Tags:      nostr.Tags{{"p", userPK.Hex()}},
			Content:   "encrypted-private-payload",
		}
		_ = privEv.Sign(walletSK)
		ws := &khatru.WebSocket{AuthedPublicKeys: []nostr.PubKey{userPK}}
		if !rlOff.PreventBroadcast(ws, nostr.Filter{Kinds: []nostr.Kind{privKind}}, privEv) {
			t.Fatalf("SECURITY FAILURE: private kind:%d broadcast allowed with NIP-42 disabled", privKind)
		}
	}

	// 3e. NIP-04 kind:4 legacy DMs MUST require NIP-42 participant auth for reads and broadcasts
	cfgGiftwrap := &config.Config{
		RelayName:              "ACE Relay DM Auth",
		RelayPubkey:            relayPK.Hex(),
		NIP42AuthEnabled:       true,
		NIP42AuthMode:          "giftwrap",
		MaxEventTags:           50,
		WSConnRateLimitPerMin:  60,
		WSEventRateLimitPerMin: 60,
	}
	rlDM := NewKhatruRelay(cfgGiftwrap, nil, memStore, nil, nil)
	rlDM.StoreEvent = func(context.Context, nostr.Event) error { return nil }
	rlDM.ReplaceEvent = func(context.Context, nostr.Event) error { return nil }
	tsDM := httptest.NewServer(rlDM)
	defer tsDM.Close()
	dmWSURL := "ws" + strings.TrimPrefix(tsDM.URL, "http")
	rlDM.ServiceURL = dmWSURL

	senderSK := nostr.Generate()
	senderPK := nostr.GetPublicKey(senderSK)
	recipSK := nostr.Generate()
	recipPK := nostr.GetPublicKey(recipSK)
	bystanderSK := nostr.Generate()

	bystanderWS, err := nostr.RelayConnect(ctx, dmWSURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatalf("connect bystander failed: %v", err)
	}
	defer bystanderWS.Close()
	time.Sleep(50 * time.Millisecond)
	_ = bystanderWS.Auth(ctx, func(_ context.Context, authEv *nostr.Event) error { return authEv.Sign(bystanderSK) })

	// Nonparticipant MUST be rejected when subscribing to sender/recipient kind:4 DMs and NIP-47/NIP-46 RPCs
	for _, privKind := range []nostr.Kind{domain.KindLegacyDM, domain.KindNIP47Request, domain.KindNIP47Response, domain.KindNIP46Bunker} {
		bystanderSub, err := bystanderWS.Subscribe(ctx, nostr.Filter{
			Kinds: []nostr.Kind{privKind},
			Tags:  nostr.TagMap{"p": []string{recipPK.Hex()}},
		}, nostr.SubscriptionOptions{})
		if err == nil {
			select {
			case <-bystanderSub.ClosedReason:
			case <-bystanderSub.EndOfStoredEvents:
				t.Fatalf("SECURITY FAILURE: nonparticipant subscription to private kind:%d was allowed", privKind)
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for nonparticipant kind:%d rejection", privKind)
			}
			bystanderSub.Unsub()
		}
	}

	// Authenticated recipient CAN subscribe and receive live kind:4 DM broadcast
	recipWS, err := nostr.RelayConnect(ctx, dmWSURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatalf("connect recip failed: %v", err)
	}
	defer recipWS.Close()
	time.Sleep(50 * time.Millisecond)
	if err := recipWS.Auth(ctx, func(_ context.Context, authEv *nostr.Event) error { return authEv.Sign(recipSK) }); err != nil {
		t.Fatalf("recip NIP-42 AUTH failed: %v", err)
	}
	recipSub, err := recipWS.Subscribe(ctx, nostr.Filter{
		Kinds: []nostr.Kind{domain.KindLegacyDM},
		Tags:  nostr.TagMap{"p": []string{recipPK.Hex()}},
	}, nostr.SubscriptionOptions{})
	if err != nil {
		t.Fatalf("authenticated recipient kind:4 subscribe failed: %v", err)
	}
	defer recipSub.Unsub()
	<-recipSub.EndOfStoredEvents

	dmEv := nostr.Event{
		PubKey:    senderPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindLegacyDM,
		Tags:      nostr.Tags{{"p", recipPK.Hex()}},
		Content:   "ciphertext?iv=abc",
	}
	_ = dmEv.Sign(senderSK)
	if err := bystanderWS.Publish(ctx, dmEv); err != nil {
		t.Fatalf("publish signed kind:4 DM failed: %v", err)
	}
	select {
	case got := <-recipSub.Events:
		if got.ID != dmEv.ID {
			t.Fatalf("unexpected DM id received by recipient: %s", got.ID.Hex())
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected authenticated recipient to receive kind:4 DM broadcast")
	}

	// Wallet Connect kind:23195 reply is delivered to the authenticated #p recipient
	nwcReplySub, err := recipWS.Subscribe(ctx, nostr.Filter{
		Kinds: []nostr.Kind{domain.KindNIP47Response},
		Tags:  nostr.TagMap{"p": []string{recipPK.Hex()}},
	}, nostr.SubscriptionOptions{})
	if err != nil {
		t.Fatalf("subscribe NWC reply failed: %v", err)
	}
	defer nwcReplySub.Unsub()
	<-nwcReplySub.EndOfStoredEvents
	nwcResp := nostr.Event{
		PubKey:    walletPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP47Response,
		Tags:      nostr.Tags{{"p", recipPK.Hex()}},
		Content:   "encrypted-nwc-reply",
	}
	_ = nwcResp.Sign(walletSK)
	if err := bystanderWS.Publish(ctx, nwcResp); err != nil {
		t.Fatalf("publish NWC 23195 reply failed: %v", err)
	}
	select {
	case got := <-nwcReplySub.Events:
		if got.ID != nwcResp.ID {
			t.Fatalf("unexpected NWC reply id: %s", got.ID.Hex())
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for NWC kind:23195 reply broadcast")
	}

	// 4. RejectConnection must ignore spoofed X-Forwarded-For when TRUSTED_PROXY_CIDRS is empty
	cfgRate := &config.Config{
		RelayName:             "ACE Rate Test",
		WSConnRateLimitPerMin: 10, // min 10, burst 20
	}
	rlRate := NewKhatruRelay(cfgRate, nil, memStore, nil, nil)
	blocked := false
	for i := 0; i < 30; i++ {
		r := httptest.NewRequest("GET", "http://relay.example/", nil)
		r.RemoteAddr = "203.0.113.9:40000"
		r.Header.Set("X-Forwarded-For", "198.51.100."+strings.Repeat("1", 1))
		if i > 0 {
			// Rotating spoofed XFF on every connection attempt must NOT bypass RejectConnection!
			r.Header.Set("X-Forwarded-For", "198.51.100."+string(rune('0'+(i%10))))
		}
		if rlRate.RejectConnection(r) {
			blocked = true
			break
		}
	}
	if !blocked {
		t.Fatalf("SECURITY FAILURE: rotating spoofed X-Forwarded-For bypassed WebSocket RejectConnection rate limiter")
	}
}

func TestNWCProvider_CreateAndLookupInvoiceAgainstGiftWrapACERelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	relaySK := nostr.Generate()
	relayPK := nostr.GetPublicKey(relaySK)
	cfg := &config.Config{
		RelayName:                "ACE NWC GiftWrap Test",
		RelayPrivkey:             nostr.HexEncodeToString(relaySK[:]),
		RelayPubkey:              relayPK.Hex(),
		NIP42AuthEnabled:         true,
		NIP42AuthMode:            "giftwrap",
		WSConnRateLimitPerMin:    300,
		WSEventRateLimitPerMin:   600,
		MaxEventTags:             64,
		JourneymanTierListingCap: 25,
	}
	memStore := &PostgresStore{}
	rl := NewKhatruRelay(cfg, nil, memStore, nil, nil)
	rl.StoreEvent = func(context.Context, nostr.Event) error { return nil }
	rl.ReplaceEvent = func(context.Context, nostr.Event) error { return nil }
	srv := httptest.NewServer(rl)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	cfg.RelayServiceURL = wsURL

	walletSK := nostr.Generate()
	walletPK := nostr.GetPublicKey(walletSK)
	clientSK := nostr.Generate()

	// Connect mock wallet service to ACE in giftwrap mode and authenticate via NIP-42
	walletWS, err := nostr.RelayConnect(ctx, wsURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatalf("wallet connect failed: %v", err)
	}
	defer walletWS.Close()
	time.Sleep(50 * time.Millisecond)
	if err := walletWS.Auth(ctx, func(_ context.Context, authEv *nostr.Event) error {
		return authEv.Sign(walletSK)
	}); err != nil {
		t.Fatalf("wallet NIP-42 auth failed: %v", err)
	}

	reqSub, err := walletWS.Subscribe(ctx, nostr.Filter{
		Kinds: []nostr.Kind{domain.KindNIP47Request},
		Tags:  nostr.TagMap{"p": []string{walletPK.Hex()}},
	}, nostr.SubscriptionOptions{})
	if err != nil {
		t.Fatalf("wallet subscribe kind:23194 failed: %v", err)
	}
	defer reqSub.Unsub()
	<-reqSub.EndOfStoredEvents

	preimageHex := strings.Repeat("ab", 32)
	preimageBytes, _ := hex.DecodeString(preimageHex)
	hashSum := sha256.Sum256(preimageBytes)
	paymentHash := hex.EncodeToString(hashSum[:])

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case reqEv, ok := <-reqSub.Events:
				if !ok {
					return
				}
				convKey, err := nip44.GenerateConversationKey(reqEv.PubKey, walletSK)
				if err != nil {
					continue
				}
				plain, err := nip44.Decrypt(reqEv.Content, convKey)
				if err != nil {
					continue
				}
				var reqMap map[string]any
				_ = json.Unmarshal([]byte(plain), &reqMap)
				method, _ := reqMap["method"].(string)

				var respPayload map[string]any
				switch method {
				case "make_invoice":
					respPayload = map[string]any{
						"result_type": "make_invoice",
						"result": map[string]any{
							"invoice":      "lnbc2500n1ptestinvoice",
							"payment_hash": paymentHash,
						},
					}
				case "lookup_invoice":
					respPayload = map[string]any{
						"result_type": "lookup_invoice",
						"result": map[string]any{
							"state":        "settled",
							"settled_at":   float64(time.Now().Unix()),
							"preimage":     preimageHex,
							"payment_hash": paymentHash,
							"amount":       float64(250000),
						},
					}
				}
				respBytes, _ := json.Marshal(respPayload)
				encResp, _ := nip44.Encrypt(string(respBytes), convKey)
				reply := nostr.Event{
					PubKey:    walletPK,
					CreatedAt: nostr.Now(),
					Kind:      domain.KindNIP47Response,
					Tags: nostr.Tags{
						{"p", reqEv.PubKey.Hex()},
						{"e", reqEv.ID.Hex()},
						{"encryption", "nip44_v2"},
					},
					Content: encResp,
				}
				_ = reply.Sign(walletSK)
				_ = walletWS.Publish(ctx, reply)
			}
		}
	}()

	nwcURI := "nostr+walletconnect://" + walletPK.Hex() +
		"?relay=" + url.QueryEscape(wsURL) +
		"&secret=" + nostr.HexEncodeToString(clientSK[:])
	provider, err := payments.NewNWCProvider(nwcURI)
	if err != nil {
		t.Fatalf("NewNWCProvider failed: %v", err)
	}

	inv, err := provider.CreateInvoice(ctx, 250, "Artisan upgrade", 600)
	if err != nil {
		t.Fatalf("CreateInvoice against giftwrap ACE Relay failed: %v", err)
	}
	if inv.Bolt11 != "lnbc2500n1ptestinvoice" || inv.PaymentHash != paymentHash {
		t.Fatalf("unexpected invoice result: %+v", inv)
	}

	status, err := provider.LookupInvoice(ctx, paymentHash)
	if err != nil {
		t.Fatalf("LookupInvoice against giftwrap ACE Relay failed: %v", err)
	}
	if !status.Settled || status.Preimage != preimageHex || status.AmountSats != 250 {
		t.Fatalf("unexpected LookupInvoice status: %+v", status)
	}
}

func TestPublishEligibilityPostgres(t *testing.T) {
	if os.Getenv("CONDUIT_LIVE_SUPABASE_TEST") != "1" {
		t.Skip("requires isolated PostgreSQL with ACE migrations")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := config.Load()
	cfg.MinPublishWoT = 0.05
	cfg.NIP42AuthEnabled = true
	cfg.NIP42AuthMode = "giftwrap"
	pool, err := db.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	rl := NewKhatruRelay(cfg, pool, &PostgresStore{}, nil, nil)
	rl.StoreEvent = func(ctx context.Context, ev nostr.Event) error { return nil }
	rl.ReplaceEvent = func(ctx context.Context, ev nostr.Event) error { return nil }
	srv := httptest.NewServer(rl)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	rl.ServiceURL = wsURL

	makeListing := func(sk nostr.SecretKey, d string) nostr.Event {
		ev := nostr.Event{
			PubKey:    nostr.GetPublicKey(sk),
			CreatedAt: nostr.Now(),
			Kind:      domain.KindProductListing,
			Tags:      nostr.Tags{{"d", d}, {"title", "Item"}, {"price", "100", "SATS"}, {"status", "active"}},
		}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		return ev
	}

	// 1. Paid/Managed grant with wot_score = 0 bypasses Conduit WoT requirement.
	paidSK := nostr.Generate()
	paidPK := paidSK.Public().Hex()
	defer pool.Exec(ctx, "DELETE FROM public.profiles WHERE pubkey=$1", paidPK)
	if _, err := pool.Exec(ctx, `INSERT INTO public.profiles(pubkey,wot_score) VALUES ($1,0)`, paidPK); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `SELECT private.replace_grant($1,'explorer','turnkey_account','sub_intro',NULL,now(),now()+interval '30 days',42,0,0,false,'{}'::text[],1)`, paidPK); err != nil {
		t.Fatal(err)
	}
	cPaid, err := nostr.RelayConnect(ctx, wsURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cPaid.Close()
	if err := cPaid.Publish(ctx, makeListing(paidSK, "paid-item")); err != nil {
		t.Fatalf("paid grant with wot=0 should bypass WoT gate, got: %v", err)
	}

	// 2. Journeyman (no grant, wot >= MinPublishWoT) requires NIP-42 auth as publishing key.
	jmSK := nostr.Generate()
	jmPK := jmSK.Public().Hex()
	defer pool.Exec(ctx, "DELETE FROM public.profiles WHERE pubkey=$1", jmPK)
	if _, err := pool.Exec(ctx, `INSERT INTO public.profiles(pubkey,wot_score) VALUES ($1,$2)`, jmPK, cfg.MinPublishWoT); err != nil {
		t.Fatal(err)
	}
	cNoAuth, err := nostr.RelayConnect(ctx, wsURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cNoAuth.Close()
	if err := cNoAuth.Publish(ctx, makeListing(jmSK, "jm-unauthed")); err == nil || !strings.Contains(err.Error(), "auth-required:") {
		t.Fatalf("expected auth-required for unauthenticated Journeyman listing, got: %v", err)
	}
	if err := cNoAuth.Auth(ctx, func(ctx context.Context, authEv *nostr.Event) error { return authEv.Sign(jmSK) }); err != nil {
		t.Fatalf("NIP-42 auth failed: %v", err)
	}
	if err := cNoAuth.Publish(ctx, makeListing(jmSK, "jm-authed")); err != nil {
		t.Fatalf("authenticated Journeyman in WoT should succeed, got: %v", err)
	}

	// 3. Ungranted non-WoT key is rejected even after NIP-42 auth.
	noWotSK := nostr.Generate()
	noWotPK := noWotSK.Public().Hex()
	defer pool.Exec(ctx, "DELETE FROM public.profiles WHERE pubkey=$1", noWotPK)
	if _, err := pool.Exec(ctx, `INSERT INTO public.profiles(pubkey,wot_score) VALUES ($1,0)`, noWotPK); err != nil {
		t.Fatal(err)
	}
	cNoWot, err := nostr.RelayConnect(ctx, wsURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cNoWot.Close()
	_ = cNoWot.Publish(ctx, makeListing(noWotSK, "trigger-auth"))
	if err := cNoWot.Auth(ctx, func(ctx context.Context, authEv *nostr.Event) error { return authEv.Sign(noWotSK) }); err != nil {
		t.Fatalf("NIP-42 auth failed: %v", err)
	}
	if err := cNoWot.Publish(ctx, makeListing(noWotSK, "no-wot-item")); err == nil || !strings.Contains(err.Error(), "insufficient Brainstorm Web of Trust") {
		t.Fatalf("expected WoT rejection for non-WoT ungranted key, got: %v", err)
	}

	// 4. Blocked profile is always rejected even if a grant row exists.
	if _, err := pool.Exec(ctx, `UPDATE public.profiles SET policy_status='blocked' WHERE pubkey=$1`, paidPK); err != nil {
		t.Fatal(err)
	}
	if err := cPaid.Publish(ctx, makeListing(paidSK, "blocked-item")); err == nil || !strings.Contains(err.Error(), "account suspended") {
		t.Fatalf("expected blocked profile rejection even with grant, got: %v", err)
	}
}
