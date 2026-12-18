package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/contextvm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/httpapi"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/payments"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/reconcile"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/relay"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
	"github.com/joho/godotenv"
)

type liveTestLightning struct {
	mu              sync.Mutex
	lastPreimageHex string
}

func (l *liveTestLightning) ProviderName() string { return "lnbits" }

func (l *liveTestLightning) Preimage() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastPreimageHex
}

func (l *liveTestLightning) CreateInvoice(_ context.Context, _ int64, _ string, expirySec int) (*payments.InvoiceResult, error) {
	pre := make([]byte, 32)
	_, _ = rand.Read(pre)
	sum := sha256.Sum256(pre)
	l.mu.Lock()
	l.lastPreimageHex = hex.EncodeToString(pre)
	l.mu.Unlock()
	return &payments.InvoiceResult{
		Bolt11:      "lnbc210u1pconduite2etest",
		PaymentHash: hex.EncodeToString(sum[:]),
		ExpiresAt:   time.Now().Unix() + int64(expirySec),
	}, nil
}

func (l *liveTestLightning) LookupInvoice(_ context.Context, paymentHash string) (*payments.InvoiceStatus, error) {
	return &payments.InvoiceStatus{
		Settled:     true,
		Preimage:    l.Preimage(),
		AmountSats:  11111,
		PaymentHash: paymentHash,
	}, nil
}

func TestLiveSupabaseFullStack(t *testing.T) {
	if os.Getenv("CONDUIT_LIVE_SUPABASE_TEST") != "1" {
		t.Skip("skipping live Supabase E2E test; set CONDUIT_LIVE_SUPABASE_TEST=1 to run")
	}
	_ = godotenv.Load("../../.env")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	relaySK := nostr.Generate()
	relayPK := nostr.GetPublicKey(relaySK)
	oracleSK := nostr.Generate()
	oraclePK := nostr.GetPublicKey(oracleSK)
	oracle2SK := nostr.Generate()
	oracle2PK := nostr.GetPublicKey(oracle2SK)
	orgSK := nostr.Generate()
	orgPK := nostr.GetPublicKey(orgSK)
	merchSK := nostr.Generate()
	merchPK := nostr.GetPublicKey(merchSK)
	buyerSK := nostr.Generate()
	buyerPK := nostr.GetPublicKey(buyerSK)

	cfg := config.Load()
	cfg.RelayPrivkey = relaySK.Hex()
	cfg.RelayPubkey = relayPK.Hex()
	cfg.ConduitRootObserverPubkey = relayPK.Hex()
	cfg.BrainstormTrustedSigners = []string{oraclePK.Hex(), oracle2PK.Hex()}
	cfg.JourneymanTierListingCap = 2
	cfg.ArtisanTierListingCap = 210
	cfg.MinPublishWoT = 0.05
	cfg.MinDiscoverWoT = 0.02
	cfg.NIP42AuthEnabled = true
	cfg.NIP42AuthMode = "giftwrap"
	cfg.NIP98AuthEnabled = true
	cfg.PaymentRateLimitPerMin = 60
	appSK := nostr.Generate()
	cfg.FeedAppPubkeys = []string{appSK.Public().Hex()}
	cfg.MonetizationRulesPath = "../../config/monetization_rules.json"
	cfg.ContextVMEnabled = true
	cfg.ContextVMAnnounceRelays = nil

	pool, err := db.NewPool(ctx, cfg)
	if err != nil {
		t.Fatalf("connect Supabase pooler failed: %v", err)
	}

	// Clean up test actors BEFORE closing the pool (`defer` runs before `t.Cleanup`, so closing
	// the pool inside `t.Cleanup` after deleting test rows ensures cleanup queries actually execute).
	var createdPaymentHashes []string
	var extraEventIDs []string
	t.Cleanup(func() {
		defer pool.Close()
		cleanCtx, cCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cCancel()
		testPKs := []string{relayPK.Hex(), oraclePK.Hex(), oracle2PK.Hex(), orgPK.Hex(), merchPK.Hex(), buyerPK.Hex()}
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.payment_challenges WHERE payment_hash = ANY($1) OR payer_pubkey = ANY($2)`, createdPaymentHashes, testPKs)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.contextvm_sessions WHERE client_pubkey = ANY($1)`, testPKs)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.wot_assertions_cache WHERE subject_pubkey = ANY($1) OR observer_pubkey = ANY($1)`, testPKs)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.entity_tags WHERE author_pubkey = ANY($1) OR target_pubkey = ANY($1)`, testPKs)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.event_deletions WHERE pubkey = ANY($1)`, testPKs)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.nostr_events WHERE pubkey = ANY($1) OR id = ANY($2)`, testPKs, extraEventIDs)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.profiles WHERE pubkey = ANY($1)`, testPKs)
	})

	rulesEng := rules.NewEngine(cfg)
	reconciler := reconcile.NewReconciler(cfg, pool, rulesEng)
	bsSvc := brainstorm.NewService(cfg, pool, reconciler)
	store := relay.NewPostgresStore(pool, reconciler)
	lnMock := &liveTestLightning{}
	l402Svc := payments.NewL402Service(cfg, pool, lnMock)
	ctxVM := contextvm.NewServer(cfg, pool, bsSvc, l402Svc)
	ctxVM.SetRulesEngine(rulesEng)
	khatruRelay := relay.NewKhatruRelay(cfg, pool, store, bsSvc, ctxVM)

	apiRouter := httpapi.NewRouter(httpapi.Dependencies{
		Cfg:   cfg,
		DB:    pool,
		Store: store,
		BS:    bsSvc,
		L402:  l402Svc,
		CtxVM: ctxVM,
		Rules: rulesEng,
	})
	ts := httptest.NewServer(httpapi.WrapRelayMux(khatruRelay, apiRouter))
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	cfg.RelayServiceURL = wsURL
	khatruRelay.ServiceURL = wsURL

	// 1. Publish ContextVM 11316 & 11317 announcements and verify persistence via Supavisor SimpleProtocol
	ctxVM.PublishAnnouncements(ctx, store.SaveEvent)
	var ctxVMStored int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.nostr_events WHERE pubkey = $1 AND kind IN (11316, 11317)`, relayPK.Hex()).Scan(&ctxVMStored); err != nil || ctxVMStored != 2 {
		t.Fatalf("expected 2 ContextVM announcement events in Supabase nostr_events, got %d (err=%v)", ctxVMStored, err)
	}

	// 2. Verify NIP-11 & /api/v1/health
	healthResp, err := http.Get(ts.URL + "/api/v1/health")
	if err != nil || healthResp.StatusCode != http.StatusOK {
		t.Fatalf("health check failed: %v", err)
	}
	healthResp.Body.Close()

	wsClient, err := nostr.RelayConnect(ctx, wsURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatalf("WebSocket connect failed: %v", err)
	}
	defer wsClient.Close()

	// 3. Anti-spam kind allowlist + Untrusted merchant write gate
	spamEv := nostr.Event{PubKey: merchPK, CreatedAt: nostr.Now(), Kind: 1, Content: "unsolicited kind 1 spam"}
	_ = spamEv.Sign(merchSK)
	if err := wsClient.Publish(ctx, spamEv); err == nil {
		t.Fatalf("expected kind:1 social spam to be rejected by ACE Relay")
	}

	mug1 := buildProductEvent(merchSK, "stoneware-mug", "Hand-Thrown Stoneware Mug", "30.00", "30406:"+merchPK.Hex()+":us-ca")
	if err := wsClient.Publish(ctx, mug1); err == nil {
		t.Fatalf("expected untrusted merchant kind:30402 publish to be rejected by WoT gate")
	}

	// Publish trusted NIP-85 kind:30382 assertions for Organizer and Merchant
	for _, subj := range []nostr.PubKey{orgPK, merchPK} {
		assertEv := nostr.Event{
			PubKey:    oraclePK,
			CreatedAt: nostr.Now(),
			Kind:      domain.KindNIP85UserAssert,
			Tags: nostr.Tags{
				{"d", subj.Hex()},
				{"observer", relayPK.Hex()},
				{"rank", "82"},
				{"followers", "350"},
			},
		}
		_ = assertEv.Sign(oracleSK)
		if err := wsClient.Publish(ctx, assertEv); err != nil {
			t.Fatalf("publish trusted kind:30382 assertion failed: %v", err)
		}
	}

	// 4. Onboard Merchant: kind:0 profile + kind:30406 US/CA shipping + 2 kind:30402 listings
	profJSON, _ := json.Marshal(map[string]any{
		"name":                "hillcountrypottery",
		"display_name":        "Hill Country Pottery",
		"about":               "Wood-fired stoneware mugs and teapots in Texas.",
		"picture":             "https://blossom.conduit.market/avatar.jpg",
		"nip05":               "pottery@conduit.market",
		"lud16":               "pottery@getalby.com",
		"return_policy":       "30-day unbroken returns",
		"cancellation_policy": "Cancel before shipment",
		"opening_hours":       map[string]any{"tz": "America/Chicago", "mon_fri": "09:00-17:00"},
	})
	profEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProfile,
		Tags:      nostr.Tags{{"payment_preference", "lud16"}, {"t", "ceramics"}, {"service_area", "US-TX"}},
		Content:   string(profJSON),
	}
	_ = profEv.Sign(merchSK)
	if err := wsClient.Publish(ctx, profEv); err != nil {
		t.Fatalf("publish kind:0 profile failed: %v", err)
	}

	shipEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindShippingOption,
		Tags: nostr.Tags{
			{"d", "us-ca"},
			{"title", "US & Canada Tracked"},
			{"price", "8.00", "USD"},
			{"service", "standard"},
			{"country", "US", "CA"},
			{"duration", "3", "7", "D"},
		},
		Content: "USPS / Canada Post",
	}
	_ = shipEv.Sign(merchSK)
	if err := wsClient.Publish(ctx, shipEv); err != nil {
		t.Fatalf("publish kind:30406 shipping option failed: %v", err)
	}

	if err := wsClient.Publish(ctx, mug1); err != nil {
		t.Fatalf("publish 1st kind:30402 failed after WoT onboarding: %v", err)
	}
	mug2 := buildProductEvent(merchSK, "espresso-cup", "Speckled Espresso Cup", "22.00", "30406:"+merchPK.Hex()+":us-ca")
	if err := wsClient.Publish(ctx, mug2); err != nil {
		t.Fatalf("publish 2nd kind:30402 failed: %v", err)
	}

	// 3rd product MUST hit JOURNEYMAN_TIER_LISTING_CAP = 2!
	teapot := buildProductEvent(merchSK, "woodfired-teapot", "Wood-Fired Teapot", "95.00", "30406:"+merchPK.Hex()+":us-ca")
	if err := wsClient.Publish(ctx, teapot); err == nil {
		t.Fatalf("expected 3rd product to be blocked by JOURNEYMAN_TIER_LISTING_CAP=2")
	}

	// Verify shopper country filtering: US shopper sees the mug; JP shopper does not!
	favUS := getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=US&limit=48")
	if !containsCoord(favUS["products"], "30402:"+merchPK.Hex()+":stoneware-mug") {
		t.Fatalf("expected US shopper favorites feed to include US/CA stoneware-mug")
	}
	favJP := getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=JP&limit=48")
	if containsCoord(favJP["products"], "30402:"+merchPK.Hex()+":stoneware-mug") {
		t.Fatalf("expected JP shopper favorites feed to exclude US/CA-only physical stoneware-mug")
	}

	personalSearch := func(observer string, want int) {
		t.Helper()
		url := ts.URL + "/api/v1/feeds/search?scope=merchants&q=tea&observer=" + observer
		proof := nostr.Event{Kind: domain.KindNIP98HTTPAuth, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", url}, {"method", "GET"}}}
		if err := proof.Sign(merchSK); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(raw))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("personal search: got %d want %d", resp.StatusCode, want)
		}
	}
	personalSearch(merchPK.Hex(), http.StatusForbidden)

	// 5. NIP-98 Merchant Telemetry + L402 Subscription Upgrade + Replay Prevention
	telemURL := ts.URL + "/api/v1/merchant/me/telemetry"
	nip98Ev := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindNIP98HTTPAuth,
		Tags:      nostr.Tags{{"u", telemURL}, {"method", "GET"}},
	}
	_ = nip98Ev.Sign(merchSK)
	nip98Raw, _ := json.Marshal(nip98Ev)
	telemReq, _ := http.NewRequest(http.MethodGet, telemURL, nil)
	telemReq.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(nip98Raw))
	telemResp, err := http.DefaultClient.Do(telemReq)
	if err != nil || telemResp.StatusCode != http.StatusOK {
		t.Fatalf("NIP-98 telemetry failed: status=%v err=%v", telemResp, err)
	}
	var telemMap map[string]any
	_ = json.NewDecoder(telemResp.Body).Decode(&telemMap)
	telemResp.Body.Close()
	shopReadyMap := telemMap["shopping_readiness"].(map[string]any)
	if shopReadyMap["merchant_shopping_ready"] != true {
		t.Fatalf("expected merchant_shopping_ready=true, got %+v", shopReadyMap)
	}

	// Replaying the exact same NIP-98 Authorization header MUST be rejected with 401!
	telemReplayReq, _ := http.NewRequest(http.MethodGet, telemURL, nil)
	telemReplayReq.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(nip98Raw))
	telemReplayResp, err := http.DefaultClient.Do(telemReplayReq)
	if err != nil || telemReplayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected NIP-98 replay to be rejected with 401, got %v", telemReplayResp)
	}
	telemReplayResp.Body.Close()

	// Trigger HTTP 402 L402 Challenge
	upBody := []byte(`{"pubkey":"` + merchPK.Hex() + `"}`)
	chalResp, err := http.Post(ts.URL+"/api/v1/subscriptions/upgrade?pubkey="+merchPK.Hex(), "application/json", bytes.NewReader(upBody))
	if err != nil || chalResp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected 402 Payment Required, got %v %v", chalResp, err)
	}
	var chalData map[string]any
	_ = json.NewDecoder(chalResp.Body).Decode(&chalData)
	chalResp.Body.Close()
	macB64 := chalData["macaroon"].(string)
	pHash := chalData["payment_hash"].(string)
	createdPaymentHashes = append(createdPaymentHashes, pHash)
	l402Token := macB64 + ":" + lnMock.Preimage()

	// Redeem L402 token -> upgrades to Artisan!
	paidReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/subscriptions/upgrade", bytes.NewReader(upBody))
	paidReq.Header.Set("Content-Type", "application/json")
	paidReq.Header.Set("Authorization", "L402 "+l402Token)
	paidResp, err := http.DefaultClient.Do(paidReq)
	if err != nil || paidResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on L402 subscription upgrade, got %v %v", paidResp, err)
	}
	paidResp.Body.Close()
	personalSearch("me", http.StatusOK)

	// Replay the exact same L402 token -> MUST fail with 401!
	replayReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/subscriptions/upgrade", bytes.NewReader(upBody))
	replayReq.Header.Set("Content-Type", "application/json")
	replayReq.Header.Set("Authorization", "L402 "+l402Token)
	replayResp, err := http.DefaultClient.Do(replayReq)
	if err != nil || replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected replayed L402 token to be rejected with 401, got %v", replayResp.StatusCode)
	}
	replayResp.Body.Close()

	// Publish a pickup-only physical listing (no shipping_option refs) BEFORE out-of-order 30406 backfill
	// to verify refreshMerchantShippingDerivedState handles empty/non-array shipping_option_refs cleanly!
	pickupPlatter := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProductListing,
		Tags: nostr.Tags{
			{"d", "pickup-platter"},
			{"title", "Kiln-Side Pickup Platter"},
			{"type", "simple", "physical"},
			{"price", "60.00", "USD"},
			{"stock", "4"},
			{"image", "https://blossom.conduit.market/platter.jpg", "1024x1024", "0"},
			{"weight", "900", "g"},
			{"location", "Austin Studio"},
			{"t", "ceramics"},
		},
		Content: "Local pickup platter",
	}
	_ = pickupPlatter.Sign(merchSK)
	if err := wsClient.Publish(ctx, pickupPlatter); err != nil {
		t.Fatalf("publish pickup-only listing failed: %v", err)
	}

	// Now out-of-order product succeeds under Artisan tier (even when referencing a not-yet-published 30406 shipping option)!
	teapotOutOrder := buildProductEvent(merchSK, "woodfired-teapot", "Wood-Fired Teapot", "95.00", "30406:"+merchPK.Hex()+":de-express")
	if err := wsClient.Publish(ctx, teapotOutOrder); err != nil {
		t.Fatalf("expected product to succeed after Artisan upgrade, got %v", err)
	}
	// Before de-express arrives, unresolved shipping_option must NOT make woodfired-teapot appear to JP shoppers!
	if containsCoord(getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=JP&limit=48")["products"], "30402:"+merchPK.Hex()+":woodfired-teapot") {
		t.Fatalf("unresolved shipping_option reference must not broaden visibility to JP")
	}

	// Publish the referenced kind:30406 shipping option AFTER the product -> backfill MUST populate DE geo-fulfillment!
	deShipEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindShippingOption,
		Tags: nostr.Tags{
			{"d", "de-express"},
			{"title", "Germany Express"},
			{"price", "18.00", "USD"},
			{"service", "express"},
			{"country", "DE"},
		},
		Content: "DHL Express DE",
	}
	_ = deShipEv.Sign(merchSK)
	if err := wsClient.Publish(ctx, deShipEv); err != nil {
		t.Fatalf("publish out-of-order DE kind:30406 failed: %v", err)
	}
	favDE := getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=DE&limit=48")
	if !containsCoord(favDE["products"], "30402:"+merchPK.Hex()+":woodfired-teapot") {
		t.Fatalf("expected out-of-order kind:30406 backfill to make woodfired-teapot discoverable for DE shoppers")
	}

	// Deleting de-express via NIP-09 MUST remove DE shipping coverage WITHOUT broadening visibility to JP!
	delDeShip := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: deShipEv.CreatedAt + 1,
		Kind:      domain.KindDeletion,
		Tags:      nostr.Tags{{"e", deShipEv.ID.Hex()}},
	}
	_ = delDeShip.Sign(merchSK)
	if err := wsClient.Publish(ctx, delDeShip); err != nil {
		t.Fatalf("delete de-express kind:30406 failed: %v", err)
	}
	if containsCoord(getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=JP&limit=48")["products"], "30402:"+merchPK.Hex()+":woodfired-teapot") {
		t.Fatalf("SECURITY/LOGIC FAILURE: deleting DE shipping option broadened woodfired-teapot visibility to JP")
	}
	if containsCoord(getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=DE&limit=48")["products"], "30402:"+merchPK.Hex()+":woodfired-teapot") {
		t.Fatalf("expected deleted DE shipping option to stop matching DE shoppers")
	}

	// Verify unfinished reconciliation recovery: if a winning raw nostr_events row exists without its marketplace_listings
	// projection, re-saving the same winning event MUST repair the missing marketplace_listings row!
	_, _ = pool.Exec(ctx, `DELETE FROM public.marketplace_listings WHERE coordinate = $1`, "30402:"+merchPK.Hex()+":espresso-cup")
	if err := store.SaveEvent(ctx, mug2); err != nil {
		t.Fatalf("re-save mug2 winner failed: %v", err)
	}
	var repairedExists bool
	_ = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.marketplace_listings WHERE coordinate = $1)`, "30402:"+merchPK.Hex()+":espresso-cup").Scan(&repairedExists)
	if !repairedExists {
		t.Fatalf("expected SaveEvent retry on stored winner to repair missing marketplace_listings projection")
	}

	// Verify local WebSocket replacements preserve upstream origin_relay attribution on both
	// addressable (30402) and replaceable (0) rows in public.nostr_events.
	importedMug := buildProductEvent(merchSK, "origin-attrib-mug", "Imported Mug v1", "22.00", "30406:"+merchPK.Hex()+":us-ca")
	importedMug.CreatedAt = nostr.Now() - 10
	_ = importedMug.Sign(merchSK)
	if err := reconcile.SaveRawAndReconcile(ctx, pool, reconciler, importedMug, "wss://search.brainstorm.world"); err != nil {
		t.Fatalf("import origin-attrib-mug failed: %v", err)
	}
	localMugV2 := buildProductEvent(merchSK, "origin-attrib-mug", "Imported Mug v2", "24.00", "30406:"+merchPK.Hex()+":us-ca")
	localMugV2.CreatedAt = importedMug.CreatedAt + 5
	_ = localMugV2.Sign(merchSK)
	if err := store.SaveEvent(ctx, localMugV2); err != nil {
		t.Fatalf("local replace origin-attrib-mug failed: %v", err)
	}
	var storedAddrID, storedAddrOrigin string
	if err := pool.QueryRow(ctx, `SELECT id, origin_relay FROM public.nostr_events WHERE pubkey = $1 AND kind = 30402 AND d_tag = 'origin-attrib-mug'`, merchPK.Hex()).Scan(&storedAddrID, &storedAddrOrigin); err != nil {
		t.Fatalf("query origin-attrib-mug failed: %v", err)
	}
	if storedAddrID != localMugV2.ID.Hex() || storedAddrOrigin != "wss://search.brainstorm.world" {
		t.Fatalf("expected addressable local replacement to keep upstream origin_relay, got id=%s origin=%q", storedAddrID, storedAddrOrigin)
	}
	importedProf := nostr.Event{
		PubKey:    buyerPK,
		CreatedAt: nostr.Now() - 10,
		Kind:      domain.KindProfile,
		Content:   `{"name":"buyer-v1"}`,
	}
	_ = importedProf.Sign(buyerSK)
	if err := reconcile.SaveRawAndReconcile(ctx, pool, reconciler, importedProf, "wss://search.brainstorm.world"); err != nil {
		t.Fatalf("import buyer profile failed: %v", err)
	}
	localProfV2 := nostr.Event{
		PubKey:    buyerPK,
		CreatedAt: importedProf.CreatedAt + 5,
		Kind:      domain.KindProfile,
		Content:   `{"name":"buyer-v2"}`,
	}
	_ = localProfV2.Sign(buyerSK)
	if err := store.SaveEvent(ctx, localProfV2); err != nil {
		t.Fatalf("local replace buyer profile failed: %v", err)
	}
	var storedRepID, storedRepOrigin string
	if err := pool.QueryRow(ctx, `SELECT id, origin_relay FROM public.nostr_events WHERE pubkey = $1 AND kind = 0`, buyerPK.Hex()).Scan(&storedRepID, &storedRepOrigin); err != nil {
		t.Fatalf("query buyer kind:0 failed: %v", err)
	}
	if storedRepID != localProfV2.ID.Hex() || storedRepOrigin != "wss://search.brainstorm.world" {
		t.Fatalf("expected replaceable local replacement to keep upstream origin_relay, got id=%s origin=%q", storedRepID, storedRepOrigin)
	}

	// Verify distinct verbatim NIP-01 addressable `d` tags (`stoneware-mug` vs ` stoneware-mug `) can be published, queried, and deleted independently
	spacedMug := buildProductEvent(merchSK, " stoneware-mug ", "Spaced Stoneware Mug", "31.00", "30406:"+merchPK.Hex()+":us-ca")
	if err := wsClient.Publish(ctx, spacedMug); err != nil {
		t.Fatalf("publish whitespace-distinct d-tag listing failed: %v", err)
	}
	var distinctMugCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.nostr_events WHERE pubkey = $1 AND kind = 30402 AND d_tag IN ('stoneware-mug', ' stoneware-mug ')`, merchPK.Hex()).Scan(&distinctMugCount)
	if distinctMugCount != 2 {
		t.Fatalf("expected 2 distinct raw addressable events for 'stoneware-mug' and ' stoneware-mug ', got %d", distinctMugCount)
	}
	delSpaced := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: spacedMug.CreatedAt + 1,
		Kind:      domain.KindDeletion,
		Tags:      nostr.Tags{{"a", "30402:" + merchPK.Hex() + ": stoneware-mug "}},
	}
	_ = delSpaced.Sign(merchSK)
	if err := wsClient.Publish(ctx, delSpaced); err != nil {
		t.Fatalf("delete whitespace-distinct d-tag failed: %v", err)
	}
	var baseMugStillStored bool
	_ = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.nostr_events WHERE pubkey = $1 AND kind = 30402 AND d_tag = 'stoneware-mug')`, merchPK.Hex()).Scan(&baseMugStillStored)
	if !baseMugStillStored {
		t.Fatalf("deleting ' stoneware-mug ' must not delete 'stoneware-mug'")
	}

	// Verify older kind:30382 assertion replay from a 2nd trusted signer does NOT downgrade newer winning WoT score
	staleAssert := nostr.Event{
		PubKey:    oracle2PK,
		CreatedAt: nostr.Now() - 30,
		Kind:      domain.KindNIP85UserAssert,
		Tags: nostr.Tags{
			{"d", merchPK.Hex()},
			{"observer", relayPK.Hex()},
			{"rank", "10"},
			{"score", "0.01"},
		},
	}
	_ = staleAssert.Sign(oracle2SK)
	if err := store.SaveEvent(ctx, staleAssert); err != nil {
		t.Fatalf("save stale oracle2 assertion failed: %v", err)
	}
	// Replay staleAssert (RowsAffected=0 on nostr_events, current winner for oracle2PK) -> must NOT overwrite 0.82!
	_ = store.SaveEvent(ctx, staleAssert)
	var currentMerchWoT float64
	_ = pool.QueryRow(ctx, `SELECT wot_score FROM public.profiles WHERE pubkey = $1`, merchPK.Hex()).Scan(&currentMerchWoT)
	if currentMerchWoT < 0.80 {
		t.Fatalf("stale assertion replay downgraded merchant wot_score to %v (expected >=0.82)", currentMerchWoT)
	}

	// Verify physical product WITHOUT weight/dimensions stays not shopping-ready after shipping backfill,
	// AND countryless pickup option does NOT emit '*' wildcard to JP shoppers!
	noWeightBowl := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProductListing,
		Tags: nostr.Tags{
			{"d", "unweighed-bowl"},
			{"title", "Unweighed Bowl"},
			{"type", "simple", "physical"},
			{"price", "28.00", "USD"},
			{"image", "https://blossom.conduit.market/bowl.jpg"},
			{"shipping_option", "30406:" + merchPK.Hex() + ":us-ca", "0"},
			{"shipping_option", "30406:" + merchPK.Hex() + ":studio-pickup", "0"},
			{"t", "ceramics"},
		},
	}
	_ = noWeightBowl.Sign(merchSK)
	if err := wsClient.Publish(ctx, noWeightBowl); err != nil {
		t.Fatalf("publish noWeightBowl failed: %v", err)
	}
	pickupOptEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindShippingOption,
		Tags: nostr.Tags{
			{"d", "studio-pickup"},
			{"title", "Austin Studio Pickup"},
			{"price", "0", "USD"},
			{"service", "pickup"},
			{"location", "Austin, TX"},
		},
	}
	_ = pickupOptEv.Sign(merchSK)
	if err := wsClient.Publish(ctx, pickupOptEv); err != nil {
		t.Fatalf("publish studio-pickup 30406 failed: %v", err)
	}
	var bowlReady bool
	_ = pool.QueryRow(ctx, `SELECT product_shopping_ready FROM public.marketplace_listings WHERE coordinate = $1`, "30402:"+merchPK.Hex()+":unweighed-bowl").Scan(&bowlReady)
	if bowlReady {
		t.Fatalf("physical listing without weight or dimensions must remain product_shopping_ready=false after shipping backfill")
	}
	if containsCoord(getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=JP&limit=48")["products"], "30402:"+merchPK.Hex()+":unweighed-bowl") {
		t.Fatalf("countryless pickup option must not override US/CA shipping restriction with worldwide '*' for JP shoppers")
	}

	// Verify a listing referencing ONLY a countryless pickup option stays visible to US shoppers
	// even when the merchant declared subdivision service_area=US-TX and later publishes an unrelated CA shipping option!
	pickupOnlyVase := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProductListing,
		Tags: nostr.Tags{
			{"d", "studio-vase"},
			{"title", "Studio Pickup Vase"},
			{"type", "simple", "physical"},
			{"price", "45.00", "USD"},
			{"image", "https://blossom.conduit.market/vase.jpg"},
			{"weight", "600", "g"},
			{"shipping_option", "30406:" + merchPK.Hex() + ":studio-pickup", "0"},
			{"t", "ceramics"},
		},
	}
	_ = pickupOnlyVase.Sign(merchSK)
	if err := wsClient.Publish(ctx, pickupOnlyVase); err != nil {
		t.Fatalf("publish studio-vase failed: %v", err)
	}
	caOnlyShip := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindShippingOption,
		Tags: nostr.Tags{
			{"d", "ca-only"},
			{"title", "Canada Only"},
			{"price", "12.00", "USD"},
			{"service", "standard"},
			{"country", "CA"},
		},
	}
	_ = caOnlyShip.Sign(merchSK)
	if err := wsClient.Publish(ctx, caOnlyShip); err != nil {
		t.Fatalf("publish ca-only 30406 failed: %v", err)
	}
	if !containsCoord(getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=US&region=US-TX&limit=48")["products"], "30402:"+merchPK.Hex()+":studio-vase") {
		t.Fatalf("expected countryless pickup-only studio-vase to remain visible to US-TX shoppers after unrelated CA shipping option")
	}

	// Verify JSON Monetization Ruleset:
	// (a) Unpaid caller hitting /api/v1/feeds/custom/verified_ready gets freemium_preview with merchant_wot_score redacted,
	//     and explicit ?limit=1 is respected even when plan free_max_limit=5!
	previewCustom := getJSONMap(t, ts.URL+"/api/v1/feeds/custom/verified_ready?country=US&limit=1")
	if previewCustom["access_grant"] != "freemium_preview" {
		t.Fatalf("expected freemium_preview grant on unpaid custom feed, got %v", previewCustom["access_grant"])
	}
	if prods, ok := previewCustom["products"].([]any); ok {
		if len(prods) > 1 {
			t.Fatalf("expected custom feed to respect ?limit=1, got %d items", len(prods))
		}
		if len(prods) > 0 {
			firstCard := prods[0].(map[string]any)
			if _, leaked := firstCard["merchant_wot_score"]; leaked {
				t.Fatalf("expected merchant_wot_score to be redacted in unpaid freemium preview")
			}
		}
	}

	// Verify format-filtered custom search + promoted slot format filtering (including paid_placements beyond MaxSlots) + per-tier subscriber boost SQL
	digGuide := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProductListing,
		Tags: nostr.Tags{
			{"d", "glaze-ebook"},
			{"title", "Stoneware Glaze Digital Guide"},
			{"type", "simple", "digital"},
			{"price", "12.00", "USD"},
			{"image", "https://blossom.conduit.market/ebook.jpg"},
			{"t", "ceramics"},
		},
	}
	_ = digGuide.Sign(merchSK)
	if err := wsClient.Publish(ctx, digGuide); err != nil {
		t.Fatalf("publish digital guide failed: %v", err)
	}
	// Insert 2 higher-priority physical paid_placements and 1 lower-priority digital paid_placement with MaxSlots=1
	_, _ = pool.Exec(ctx, `
		INSERT INTO public.paid_placements (target_coordinate, pubkey, feed_scope, priority_order, status, starts_at, expires_at)
		VALUES
		  ($1, $4, 'all', 1, 'active', NOW() - INTERVAL '1 minute', NOW() + INTERVAL '1 hour'),
		  ($2, $4, 'all', 2, 'active', NOW() - INTERVAL '1 minute', NOW() + INTERVAL '1 hour'),
		  ($3, $4, 'all', 3, 'active', NOW() - INTERVAL '1 minute', NOW() + INTERVAL '1 hour')`,
		"30402:"+merchPK.Hex()+":stoneware-mug",
		"30402:"+merchPK.Hex()+":espresso-cup",
		"30402:"+merchPK.Hex()+":glaze-ebook",
		merchPK.Hex(),
	)

	snapRules, _ := rulesEng.Snapshot()
	snapRules.Placement.EnableSubscriberPlacementBoost = true
	snapRules.Placement.PromotedSlots.Enabled = true
	snapRules.Placement.PromotedSlots.MaxSlots = 1
	snapRules.Placement.PromotedSlots.PinnedCoordinates = nil
	rulesBytes, _ := json.Marshal(snapRules)
	_ = rulesEng.LoadFromJSON(rulesBytes, "test_override")

	digitalCustom := getJSONMap(t, ts.URL+"/api/v1/feeds/custom/verified_ready?q=Guide&format=digital&country=US")
	if containsCoord(digitalCustom["products"], "30402:"+merchPK.Hex()+":stoneware-mug") {
		t.Fatalf("expected promoted physical stoneware-mug NOT to leak into format=digital custom feed")
	}
	if !containsCoord(digitalCustom["products"], "30402:"+merchPK.Hex()+":glaze-ebook") {
		t.Fatalf("expected eligible digital paid_placement glaze-ebook not to be crowded out by physical placements")
	}
	physicalCustom := getJSONMap(t, ts.URL+"/api/v1/feeds/custom/verified_ready?q=Kiln-Side&format=physical&country=US")
	if !containsCoord(physicalCustom["products"], "30402:"+merchPK.Hex()+":pickup-platter") {
		t.Fatalf("expected format=physical custom search to find local pickup-platter")
	}
	favBoosted := getJSONMap(t, ts.URL+"/api/v1/feeds/favorites?country=US&limit=48")
	if !containsCoord(favBoosted["products"], "30402:"+merchPK.Hex()+":stoneware-mug") {
		t.Fatalf("expected subscriber-boosted queryWeightedProducts to succeed under SimpleProtocol")
	}
	_ = rulesEng.LoadFromFile(cfg.MonetizationRulesPath)

	// (b) Simulate an invalid Artisan row that explicitly bundled feeds and a wildcard.
	if _, err := pool.Exec(ctx, `UPDATE public.subscriber_entitlements
   SET entitled_capabilities=ARRAY['*','feed:firehose','wot:export','feed:custom:verified_ready']
   WHERE pubkey=$1`, merchPK.Hex()); err != nil {
		t.Fatal(err)
	}
	signed := func(sk nostr.SecretKey, url string) string {
		t.Helper()
		proof := nostr.Event{Kind: domain.KindNIP98HTTPAuth, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", url}, {"method", "GET"}, {"nonce", nostr.Generate().Public().Hex()}}}
		if err := proof.Sign(sk); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		return "Nostr " + base64.StdEncoding.EncodeToString(raw)
	}
	getFeed := func(url, appProof, userProof, token string, want int) map[string]any {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if appProof != "" {
			req.Header.Set("X-Conduit-App-Auth", appProof)
		}
		if userProof != "" {
			req.Header.Set("X-Nostr-Auth", userProof)
		}
		if token != "" {
			req.Header.Set("Authorization", "L402 "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var data map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("GET %s status=%d want=%d: %v", url, resp.StatusCode, want, data["error"])
		}
		return data
	}
	for path, price := range map[string]float64{"/pro/wot/export": 10, "/pro/feeds/firehose": 25, "/feeds/custom/verified_ready?full=true": 15} {
		url := ts.URL + "/api/v1" + path
		challenge := getFeed(url, "", signed(merchSK, url), "", 402)
		if challenge["amount_sats"] != price {
			t.Fatalf("%s: expected %.0f sats, got %v", path, price, challenge["amount_sats"])
		}
		createdPaymentHashes = append(createdPaymentHashes, challenge["payment_hash"].(string))
		token := challenge["macaroon"].(string) + ":" + lnMock.Preimage()
		appProof := signed(appSK, url)
		if data := getFeed(url, appProof, "", "", 200); data["access_grant"] != "allowlisted_app" {
			t.Fatal(data["access_grant"])
		}
		getFeed(url, appProof, "", "", 401)
		if data := getFeed(url, "", signed(merchSK, url), token, 200); data["access_grant"] != "l402_paid" {
			t.Fatal(data["access_grant"])
		}
		getFeed(url, "", signed(merchSK, url), token, 401)
	}
	searchURL := ts.URL + "/api/v1/feeds/search?observer=me&q=books"
	getFeed(searchURL, signed(appSK, searchURL), "", "", 401)
	getFeed(searchURL, signed(appSK, searchURL), signed(merchSK, searchURL), "", 200)
	getFeed(searchURL, signed(appSK, searchURL), signed(buyerSK, searchURL), "", 403)

	// (c) Attempting to claim 42,000-sat 'patron' tier using an 11,111-sat 'subscription_artisan' L402 token MUST be rejected!
	artisanChal2, err := l402Svc.MintChallenge(ctx, "l402", "subscription_artisan", 11111, merchPK.Hex(), "", "")
	if err != nil {
		t.Fatalf("mint artisanChal2 failed: %v", err)
	}
	createdPaymentHashes = append(createdPaymentHashes, artisanChal2.PaymentHash)
	downgradeAttempt, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/subscriptions/upgrade", bytes.NewReader([]byte(`{"pubkey":"`+merchPK.Hex()+`","tier":"patron"}`)))
	downgradeAttempt.Header.Set("Content-Type", "application/json")
	downgradeAttempt.Header.Set("Authorization", "L402 "+artisanChal2.MacaroonB64+":"+lnMock.Preimage())
	downgradeResp, err := http.DefaultClient.Do(downgradeAttempt)
	if err != nil || downgradeResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("SECURITY FAILURE: 11,111 artisan token was accepted for 42,000 patron upgrade (status=%v)", downgradeResp)
	}
	downgradeResp.Body.Close()

	// (d) Verify renewal duration stacking: renewing Artisan while active MUST extend subscription_expires_at (~60d),
	//     NOT clobber it back down to 30d when trg_sync_profile_entitlement fires!
	var expBeforeRenewal time.Time
	if err := pool.QueryRow(ctx, `SELECT subscription_expires_at FROM public.profiles WHERE pubkey = $1`, merchPK.Hex()).Scan(&expBeforeRenewal); err != nil {
		t.Fatalf("read initial subscription_expires_at failed: %v", err)
	}
	renewChal, err := l402Svc.MintChallenge(ctx, "l402", "subscription_artisan", 11111, merchPK.Hex(), "", "")
	if err != nil {
		t.Fatalf("mint renewChal failed: %v", err)
	}
	createdPaymentHashes = append(createdPaymentHashes, renewChal.PaymentHash)
	renewReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/subscriptions/upgrade", bytes.NewReader(upBody))
	renewReq.Header.Set("Content-Type", "application/json")
	renewReq.Header.Set("Authorization", "L402 "+renewChal.MacaroonB64+":"+lnMock.Preimage())
	renewResp, err := http.DefaultClient.Do(renewReq)
	if err != nil || renewResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on Artisan renewal, got %v %v", renewResp, err)
	}
	renewResp.Body.Close()

	var expAfterRenewal time.Time
	if err := pool.QueryRow(ctx, `SELECT subscription_expires_at FROM public.profiles WHERE pubkey = $1`, merchPK.Hex()).Scan(&expAfterRenewal); err != nil {
		t.Fatalf("read renewed subscription_expires_at failed: %v", err)
	}
	if expAfterRenewal.Sub(expBeforeRenewal) < 29*24*time.Hour {
		t.Fatalf("expected Artisan renewal to stack +30d onto existing expiry (%v), got %v", expBeforeRenewal, expAfterRenewal)
	}

	// (e) Verify Supabase trigger `trg_sync_profile_entitlement`: revoking in `subscriber_entitlements`
	// immediately resets `profiles.subscription_tier` to 'journeyman', and re-activating restores 'artisan'!
	_, err = pool.Exec(ctx, `UPDATE public.subscriber_entitlements SET status = 'revoked' WHERE pubkey = $1`, merchPK.Hex())
	if err != nil {
		t.Fatalf("revoke subscriber_entitlements failed: %v", err)
	}
	var syncedTier string
	_ = pool.QueryRow(ctx, `SELECT subscription_tier FROM public.profiles WHERE pubkey = $1`, merchPK.Hex()).Scan(&syncedTier)
	if syncedTier != "journeyman" {
		t.Fatalf("expected Supabase trigger to reset profiles.subscription_tier to 'journeyman', got %q", syncedTier)
	}
	_, _ = pool.Exec(ctx, `UPDATE public.subscriber_entitlements SET status = 'active' WHERE pubkey = $1`, merchPK.Hex())
	_ = pool.QueryRow(ctx, `SELECT subscription_tier FROM public.profiles WHERE pubkey = $1`, merchPK.Hex()).Scan(&syncedTier)
	if syncedTier != "artisan" {
		t.Fatalf("expected Supabase trigger to restore profiles.subscription_tier to 'artisan', got %q", syncedTier)
	}

	// 6. PR #15 Three-Layer Event Markets Redesign + Automatic terms_hash Invalidation
	startTS := time.Now().Unix() - 300
	endTS := time.Now().Unix() + 3600
	loc := "Austin Craft Hall"

	occEv := nostr.Event{
		PubKey:    orgPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCalendarTime,
		Tags: nostr.Tags{
			{"d", "ep-live-1"},
			{"title", "Austin Craft Night"},
			{"start", int64ToStr(startTS)},
			{"end", int64ToStr(endTS)},
			{"location", loc},
		},
	}
	_ = occEv.Sign(orgSK)
	if err := wsClient.Publish(ctx, occEv); err != nil {
		t.Fatalf("publish kind:31923 occurrence failed: %v", err)
	}

	mktEv := nostr.Event{
		PubKey:    orgPK,
		CreatedAt: nostr.Timestamp(time.Now().Unix()),
		Kind:      domain.KindEventMarket,
		Tags: nostr.Tags{
			{"d", "austin-market"},
			{"title", "Austin Makers Market"},
			{"status", "open"},
			{"schedule", "31923:" + orgPK.Hex() + ":ep-live-1"},
			{"collection", "split", "optional", "500", "5% split"},
			{"merchant", merchPK.Hex(), "merchant_present", "Booth B2"},
		},
	}
	_ = mktEv.Sign(orgSK)
	if err := wsClient.Publish(ctx, mktEv); err == nil {
		t.Fatal("free organizer published a market")
	}
	if err := reconcile.SaveRawAndReconcile(ctx, pool, reconciler, mktEv, "wss://other.example"); !reconcile.IsPermanentRejection(err) {
		t.Fatalf("expected rejected remote market, got %v", err)
	}
	var stored bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM public.nostr_events WHERE id=$1)
        OR EXISTS(SELECT FROM public.event_markets WHERE event_id=$1)`, mktEv.ID.Hex()).Scan(&stored); err != nil || stored {
		t.Fatalf("unauthorized market stored=%v, err=%v", stored, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.subscriber_entitlements
        (pubkey, tier, source, expires_at) VALUES ($1, 'artisan', 'admin_grant', NOW()+interval '1 day')`, orgPK.Hex()); err != nil {
		t.Fatal(err)
	}
	if err := wsClient.Publish(ctx, mktEv); err != nil {
		t.Fatalf("publish kind:30409 market failed: %v", err)
	}

	termsHash := domain.ComputeEventTermsHash(startTS, endTS, loc, "split", "optional", 500)
	boothEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindMerchantBooth,
		Tags: nostr.Tags{
			{"d", "austin-market:ep-live-1"},
			{"market", "30409:" + orgPK.Hex() + ":austin-market"},
			{"occurrence", "31923:" + orgPK.Hex() + ":ep-live-1", occEv.ID.Hex()},
			{"terms_hash", termsHash},
			{"status", "accepted"},
			{"handoff", "merchant_present", "Booth B2"},
			{"item", "30402:" + merchPK.Hex() + ":stoneware-mug", "15", "24.00", "USD"},
		},
	}
	_ = boothEv.Sign(merchSK)
	if err := wsClient.Publish(ctx, boothEv); err != nil {
		t.Fatalf("publish kind:30410 booth failed: %v", err)
	}

	mktCoord := "30409:" + orgPK.Hex() + ":austin-market"
	catBefore := getJSONMap(t, ts.URL+"/api/v1/feeds/events/"+mktCoord+"/catalog")
	if int(catBefore["count"].(float64)) != 1 {
		t.Fatalf("expected 1 verified booth SKU in event catalog, got %+v", catBefore)
	}

	// Organizer hikes fee to 1500 bps -> booth terms_hash MUST automatically invalidate!
	mktHikeEv := mktEv
	mktHikeEv.CreatedAt = mktEv.CreatedAt + 2
	mktHikeEv.Tags = nostr.Tags{
		{"d", "austin-market"},
		{"title", "Austin Makers Market"},
		{"status", "open"},
		{"schedule", "31923:" + orgPK.Hex() + ":ep-live-1"},
		{"collection", "split", "optional", "1500", "15% split hike"},
		{"merchant", merchPK.Hex(), "merchant_present", "Booth B2"},
	}
	_ = mktHikeEv.Sign(orgSK)
	if err := wsClient.Publish(ctx, mktHikeEv); err != nil {
		t.Fatalf("publish updated kind:30409 failed: %v", err)
	}

	catAfter := getJSONMap(t, ts.URL+"/api/v1/feeds/events/"+mktCoord+"/catalog")
	if int(catAfter["count"].(float64)) != 0 {
		t.Fatalf("expected booth SKU to be invalidated after organizer fee hike, got %+v", catAfter)
	}

	for _, change := range []string{
		"SET status = 'revoked'",
		"SET status = 'active', starts_at = NOW()-interval '2 days', expires_at = NOW()-interval '1 day'",
		"SET starts_at = NOW()+interval '1 day', expires_at = NOW()+interval '2 days'",
	} {
		if _, err := pool.Exec(ctx, "UPDATE public.subscriber_entitlements "+change+" WHERE pubkey=$1", orgPK.Hex()); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveEvent(ctx, mktHikeEv); !reconcile.IsPermanentRejection(err) {
			t.Fatalf("market update admitted after %s: %v", change, err)
		}
	}

	// 7. NIP-42 Gift-Wrap (kind:1059) Read Protection + Supabase PostgREST RLS Verification
	gwSenderSK := nostr.Generate()
	gwEv := nostr.Event{
		PubKey:    nostr.GetPublicKey(gwSenderSK),
		CreatedAt: nostr.Now(),
		Kind:      domain.KindGiftWrap,
		Tags:      nostr.Tags{{"p", buyerPK.Hex()}},
		Content:   "nip44_sealed_order_ciphertext",
	}
	_ = gwEv.Sign(gwSenderSK)
	if err := wsClient.Publish(ctx, gwEv); err != nil {
		t.Fatalf("publish kind:1059 gift wrap failed: %v", err)
	}
	extraEventIDs = append(extraEventIDs, gwEv.ID.Hex())

	// Unauthenticated REQ for kind:1059 MUST fail with CLOSED
	gwFilter := nostr.Filter{Kinds: []nostr.Kind{domain.KindGiftWrap}, Tags: nostr.TagMap{"p": []string{buyerPK.Hex()}}}
	unauthSub, err := wsClient.Subscribe(ctx, gwFilter, nostr.SubscriptionOptions{})
	if err == nil {
		select {
		case <-unauthSub.ClosedReason:
		case received := <-unauthSub.Events:
			t.Fatalf("SECURITY FAILURE: unauthenticated client received kind:1059 gift wrap %s!", received.ID.Hex())
		case <-time.After(2 * time.Second):
		}
		unauthSub.Unsub()
	}

	// Authenticate via NIP-42 as buyerPK and verify kind:1059 is now delivered!
	buyerWS, err := nostr.RelayConnect(ctx, wsURL, nostr.RelayOptions{})
	if err != nil {
		t.Fatalf("buyerWS connect failed: %v", err)
	}
	defer buyerWS.Close()

	// Trigger challenge first, authenticate once deterministically, then subscribe
	firstTry, _ := buyerWS.Subscribe(ctx, gwFilter, nostr.SubscriptionOptions{})
	if firstTry != nil {
		<-firstTry.ClosedReason
	}
	time.Sleep(50 * time.Millisecond)
	if err := buyerWS.Auth(ctx, func(_ context.Context, authEv *nostr.Event) error {
		return authEv.Sign(buyerSK)
	}); err != nil {
		t.Fatalf("NIP-42 Auth failed: %v", err)
	}

	authedSub, err := buyerWS.Subscribe(ctx, gwFilter, nostr.SubscriptionOptions{})
	if err != nil {
		t.Fatalf("authenticated kind:1059 subscribe failed: %v", err)
	}
	select {
	case gotGW := <-authedSub.Events:
		if gotGW.ID != gwEv.ID {
			t.Fatalf("unexpected gift wrap ID: %s", gotGW.ID.Hex())
		}
	case reason := <-authedSub.ClosedReason:
		t.Fatalf("authenticated kind:1059 subscription unexpectedly closed: %s", reason)
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for authenticated kind:1059 gift wrap")
	}
	authedSub.Unsub()

	// Verify Supabase PostgREST Data API blocks kind:1059 & payment_challenges for publishable/anon callers!
	restBase := os.Getenv("CONDUIT_SUPABASE_REST_URL")
	pubKey := os.Getenv("CONDUIT_SUPABASE_PUBLISHABLE_KEY")
	if restBase != "" && pubKey != "" {
		for _, path := range []string{"/nostr_events?kind=eq.1059&select=id", "/payment_challenges?select=payment_hash"} {
			req, _ := http.NewRequest(http.MethodGet, restBase+path, nil)
			req.Header.Set("apikey", pubKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("PostgREST RLS check request failed: %v", err)
			}
			var rows []any
			_ = json.NewDecoder(resp.Body).Decode(&rows)
			resp.Body.Close()
			if len(rows) != 0 {
				t.Fatalf("SECURITY FAILURE: PostgREST leaked %d rows on %s!", len(rows), path)
			}
		}
	}

	// 8. ContextVM NIP-44 Encrypted Paid Tool Call (`export_wot_dataset` with `direct_payment` L402)
	wotBundle, err := l402Svc.MintChallenge(ctx, "contextvm_cep8", "tool:export_wot_dataset", cfg.WoTExportPriceSats, buyerPK.Hex(), "", "")
	if err != nil {
		t.Fatalf("mint ContextVM L402 challenge failed: %v", err)
	}
	createdPaymentHashes = append(createdPaymentHashes, wotBundle.PaymentHash)
	wotToken := wotBundle.MacaroonB64 + ":" + lnMock.Preimage()

	ctxReplySub, err := buyerWS.Subscribe(ctx, nostr.Filter{
		Kinds: []nostr.Kind{domain.KindCtxVMEphemeral},
		Tags:  nostr.TagMap{"p": []string{buyerPK.Hex()}},
	}, nostr.SubscriptionOptions{})
	if err != nil {
		t.Fatalf("subscribe ContextVM response failed: %v", err)
	}
	defer ctxReplySub.Unsub()

	convKey, _ := nip44.GenerateConversationKey(relayPK, buyerSK)
	mcpPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      77,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "export_wot_dataset",
			"arguments": map[string]any{"min_wot": 0.5, "limit": 20},
		},
	})
	encMCP, _ := nip44.Encrypt(string(mcpPayload), convKey)
	mcpEv := nostr.Event{
		PubKey:    buyerPK,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindCtxVMEphemeral,
		Tags: nostr.Tags{
			{"p", relayPK.Hex()},
			{"direct_payment", "l402", wotToken},
		},
		Content: encMCP,
	}
	_ = mcpEv.Sign(buyerSK)
	if err := buyerWS.Publish(ctx, mcpEv); err != nil {
		t.Fatalf("publish ContextVM 25910 event failed: %v", err)
	}

	select {
	case replyEv := <-ctxReplySub.Events:
		dec, err := nip44.Decrypt(replyEv.Content, convKey)
		if err != nil {
			t.Fatalf("decrypt ContextVM response failed: %v", err)
		}
		if !strings.Contains(dec, merchPK.Hex()) {
			t.Fatalf("expected ContextVM export_wot_dataset response to contain merchant %s, got %s", merchPK.Hex(), dec)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for ContextVM 25910 response")
	}

	// 9. Verify BOTH Local Postgres FTS Fallback AND Live Brainstorm NIP-50 -> Cache_Fresh Pipeline
	fallbackSearch := getJSONMap(t, ts.URL+"/api/v1/feeds/search?q=pottery&scope=merchants&limit=5")
	if fallbackSearch["source"] != "postgres_local_fallback" {
		t.Fatalf("expected postgres_local_fallback for unindexed test observer, got %v", fallbackSearch["source"])
	}
	if len(fallbackSearch["merchants"].([]any)) == 0 {
		t.Fatalf("expected local FTS fallback to find Hill Country Pottery")
	}

	liveURL := ts.URL + "/api/v1/feeds/search?q=pottery%20include:spam&scope=merchants&min_wot=0&limit=3"
	liveSearch1 := getJSONMap(t, liveURL)
	src1, _ := liveSearch1["source"].(string)
	t.Logf("Live Brainstorm search #1 source=%s", src1)
	if src1 == "brainstorm_live" {
		if len(liveSearch1["merchants"].([]any)) == 0 {
			t.Fatalf("expected live Brainstorm search to reconcile and hydrate merchants into Supabase")
		}
		liveSearch2 := getJSONMap(t, liveURL)
		if liveSearch2["source"] != "cache_fresh" {
			t.Fatalf("expected 2nd identical Brainstorm search to hit Supabase cache_fresh, got %v", liveSearch2["source"])
		}
		t.Logf("Live Brainstorm search #2 source=%s (reconciled merchants=%d)", liveSearch2["source"], len(liveSearch2["merchants"].([]any)))
	}
}

func buildProductEvent(sk nostr.SecretKey, dTag, title, price, shipCoord string) nostr.Event {
	pk := nostr.GetPublicKey(sk)
	ev := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      domain.KindProductListing,
		Tags: nostr.Tags{
			{"d", dTag},
			{"title", title},
			{"type", "simple", "physical"},
			{"price", price, "USD"},
			{"stock", "25"},
			{"image", "https://blossom.conduit.market/" + dTag + ".jpg", "1024x1024", "0"},
			{"weight", "420", "g"},
			{"shipping_option", shipCoord, "0"},
			{"t", "ceramics"},
		},
		Content: title + " description",
	}
	_ = ev.Sign(sk)
	return ev
}

func getJSONMap(t *testing.T, url string) map[string]any {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned HTTP %d", url, resp.StatusCode)
	}
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode %s failed: %v", url, err)
	}
	return m
}

func containsCoord(itemsAny any, target string) bool {
	arr, ok := itemsAny.([]any)
	if !ok {
		return false
	}
	for _, it := range arr {
		if m, ok := it.(map[string]any); ok && m["coordinate"] == target {
			return true
		}
	}
	return false
}

func int64ToStr(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
