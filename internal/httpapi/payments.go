package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/auth"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/payments"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
	"github.com/go-chi/chi/v5"
)

func (d *Dependencies) handlePaymentDiscovery(w http.ResponseWriter, r *http.Request) {
	var tools any
	if d.CtxVM != nil {
		tools = d.CtxVM.Tools()
	}
	ruleset, rulesSource := d.Rules.Snapshot()
	artisanPrice := d.Cfg.ArtisanTierPriceSats
	if t, ok := ruleset.Tiers["artisan"]; ok && t.PriceSats > 0 {
		artisanPrice = t.PriceSats
	} else if c, ok := ruleset.Capabilities["subscription:artisan"]; ok && c.PriceSats > 0 {
		artisanPrice = c.PriceSats
	}
	wotPrice := d.Cfg.WoTExportPriceSats
	if c, ok := ruleset.Capabilities["wot:export"]; ok && c.PriceSats > 0 {
		wotPrice = c.PriceSats
	}
	firehosePrice := d.Cfg.FirehoseQueryPriceSats
	if c, ok := ruleset.Capabilities["feed:firehose"]; ok && c.PriceSats > 0 {
		firehosePrice = c.PriceSats
	}
	subscriptions := make(map[string]int64, len(ruleset.Tiers))
	for id, t := range ruleset.Tiers {
		if t.PriceSats > 0 {
			subscriptions[id] = t.PriceSats
		}
	}
	apiPricing := make(map[string]int64)
	for capKey, pol := range ruleset.Capabilities {
		if rules.IsApplicationCapability(capKey) && pol.Enabled {
			apiPricing[capKey] = pol.PriceSats
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lightning_provider": d.Cfg.LightningProvider,
		"ruleset_id":         ruleset.RulesetID,
		"ruleset_version":    ruleset.Version,
		"ruleset_source":     rulesSource,
		"l402": map[string]any{
			"subscription_artisan_sats": artisanPrice,
			"subscriptions_sats":        subscriptions,
			"marketplace_api_sats":      apiPricing,
			"wot_export_sats":           wotPrice,
			"firehose_query_sats":       firehosePrice,
			"endpoints": map[string]string{
				"subscription_upgrade": "POST /api/v1/subscriptions/upgrade",
				"search":               "GET /api/v1/feeds/search",
				"events":               "GET /api/v1/feeds/events",
				"category_products":    "GET /api/v1/feeds/categories/{slug}",
				"following":            "GET /api/v1/feeds/following",
				"favorites":            "GET /api/v1/feeds/favorites",
				"event_catalog":        "GET /api/v1/feeds/events/{marketRef}/catalog",
				"merchant_profile":     "GET /api/v1/merchants/{pubkey}",
				"product_lookup":       "GET /api/v1/products/{coordinate}",
				"event_lookup":         "GET /api/v1/events/{marketRef}",
				"wot_export":           "GET /api/v1/pro/wot/export",
				"firehose":             "GET /api/v1/pro/feeds/firehose",
				"custom_feeds":         "GET /api/v1/feeds/custom/{feedKey}",
				"placement_boost":      "POST /api/v1/placements/boost",
				"ruleset":              "GET /api/v1/payments/ruleset",
			},
		},
		"tiers":     ruleset.Tiers,
		"placement": ruleset.Placement,
		"contextvm": map[string]any{
			"enabled":              d.Cfg.ContextVMEnabled,
			"server_pubkey":        d.Cfg.RelayPubkey,
			"relay_ws":             d.Cfg.RelayServiceURL,
			"announce_relays":      d.Cfg.ContextVMAnnounceRelays,
			"announcement_kinds":   []int{11316, 11317},
			"transport_kind":       25910,
			"pmis":                 []string{"bitcoin-lightning-bolt11", "l402"},
			"payment_interactions": []string{"transparent", "explicit_gating"},
			"encryption_nip44_v2":  d.Cfg.ContextVMSupportEncryption,
			"capabilities":         tools,
		},
	})
}

func (d *Dependencies) handleGetMonetizationRuleset(w http.ResponseWriter, _ *http.Request) {
	ruleset, source := d.Rules.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"source":  source,
		"ruleset": ruleset,
	})
}

func (d *Dependencies) handlePaymentStatus(w http.ResponseWriter, r *http.Request) {
	if d.L402 == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "payment rail disabled"})
		return
	}
	hash := chi.URLParam(r, "paymentHash")
	st, err := d.L402.CheckOrPollSettlement(r.Context(), hash)
	if err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, payments.ErrInvalidPaymentHash):
			status = http.StatusBadRequest
		case errors.Is(err, payments.ErrUnknownPaymentChallenge):
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (d *Dependencies) handleLNBitsWebhook(w http.ResponseWriter, r *http.Request) {
	secret := strings.TrimSpace(r.Header.Get("X-Webhook-Secret"))
	if !payments.VerifyWebhookSecret(d.Cfg.LNBitsWebhookSecret, secret) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid X-Webhook-Secret header"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var payload struct {
		PaymentHash string `json:"payment_hash"`
		Preimage    string `json:"preimage"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid webhook payload"})
		return
	}
	hashLower := strings.ToLower(strings.TrimSpace(payload.PaymentHash))
	preLower := strings.ToLower(strings.TrimSpace(payload.Preimage))
	if !nostr.IsValid32ByteHex(hashLower) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-hex payment_hash"})
		return
	}

	// Defense in depth: never mark an invoice settled on webhook call alone unless either
	// (a) SHA256(preimage) == payment_hash, OR (b) live LookupInvoice against LNBits confirms settlement!
	verified := false
	if preLower != "" && payments.VerifyPreimageMatchesHash(preLower, hashLower) {
		verified = true
	} else if d.L402 != nil {
		if st, err := d.L402.CheckOrPollSettlement(r.Context(), hashLower); err == nil && st.Settled {
			verified = true
			if preLower == "" {
				preLower = st.Preimage
			}
		}
	}
	if !verified {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "webhook settlement could not be cryptographically or upstream verified"})
		return
	}

	if d.DB != nil {
		_, _ = d.DB.Exec(r.Context(), `
			UPDATE public.payment_challenges
			SET status = 'settled', preimage = NULLIF($2, ''), settled_at = COALESCE(settled_at, NOW())
			WHERE payment_hash = $1 AND status = 'pending'`, hashLower, preLower)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}

func (d *Dependencies) handleSubscriptionUpgrade(w http.ResponseWriter, r *http.Request) {
	if d.L402 == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Lightning L402 payment rail disabled"})
		return
	}

	// Peek body safely so `tier` and `pubkey` are validated BEFORE minting or consuming an L402 payment
	var rawBody []byte
	if r.Body != nil {
		var rErr error
		rawBody, rErr = io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024))
		if rErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(rawBody))
	}

	var body struct {
		Pubkey string `json:"pubkey"`
		Tier   string `json:"tier"`
	}
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request body"})
			return
		}
	}

	tierName := strings.ToLower(strings.TrimSpace(body.Tier))
	if tierName == "" {
		tierName = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("tier")))
	}
	if tierName == "" {
		tierName = "artisan"
	}

	tierSpec, tierExists := d.Rules.Tier(tierName)
	if !tierExists || tierSpec.PriceSats <= 0 || tierSpec.DurationDays <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown or non-purchasable subscription tier: " + tierName})
		return
	}
	if pol, hasCap := d.Rules.Capability("subscription:" + tierName); hasCap && !pol.Enabled {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "subscription tier '" + tierName + "' is disabled in ruleset"})
		return
	}

	// Resolve and validate target pubkey BEFORE calling RequirePaymentForActor so missing/invalid/mismatched
	// pubkeys can never mint unbound upgrade invoices or burn a paid L402 token!
	pk := strings.ToLower(strings.TrimSpace(body.Pubkey))
	if pk == "" {
		pk = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("pubkey")))
	}
	nip98PK, hasNIP98 := auth.GetNIP98Pubkey(r.Context())
	if pk == "" && hasNIP98 {
		pk = nip98PK
	}
	if pk == "" {
		pk = payments.PeekMacaroonPubkey(payments.ExtractL402AuthorizationToken(r))
	}
	if !nostr.IsValid32ByteHex(pk) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid 64-char hex pubkey required"})
		return
	}
	if hasNIP98 && pk != nip98PK {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "target pubkey does not match NIP-98 authenticated pubkey"})
		return
	}

	// Only the target key may replace its grant. Payment alone proves no ownership.
	if !d.Cfg.NIP98AuthEnabled {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription checkout requires NIP-98 verification"})
		return
	}
	if !hasNIP98 && payments.ExtractL402AuthorizationToken(r) != "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign the paid retry with X-Nostr-Auth"})
		return
	}
	l402CapName := "subscription_" + tierName
	d.L402.RequirePaymentForActor(tierSpec.PriceSats, l402CapName, pk)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
		paymentHash, _ := payments.GetSettledPaymentHash(r2.Context())
		grantedSpec, err := d.Rules.GrantSubscriptionEntitlement(r2.Context(), d.DB, pk, tierName, "l402", paymentHash)
		if err != nil {
			writeJSON(w2, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}

		writeJSON(w2, http.StatusOK, map[string]any{
			"status":                "upgraded",
			"pubkey":                pk,
			"subscription_tier":     tierName,
			"active_listing_cap":    grantedSpec.ActiveListingCap,
			"entitled_capabilities": grantedSpec.EntitledCapabilities,
			"payment_hash":          paymentHash,
		})
	})).ServeHTTP(w, r)
}

func (d *Dependencies) handlePurchasePlacementBoost(w http.ResponseWriter, r *http.Request) {
	plPolicy := d.Rules.Placement()
	if !plPolicy.PromotedSlots.Enabled {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "promoted product placements are currently disabled in monetization_rules.json"})
		return
	}
	if pol, hasPol := d.Rules.Capability("placement:boost"); hasPol && !pol.Enabled {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "capability 'placement:boost' is currently disabled in the active monetization ruleset"})
		return
	}

	rawBody, rErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024))
	if rErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(rawBody))

	var body struct {
		Coordinate string `json:"coordinate"`
		FeedScope  string `json:"feed_scope"`
	}
	if err := json.Unmarshal(rawBody, &body); err != nil || !strings.HasPrefix(body.Coordinate, "30402:") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected 30402:<pubkey>:<d> product coordinate"})
		return
	}
	parts := strings.SplitN(body.Coordinate, ":", 3)
	if len(parts) != 3 || !nostr.IsValid32ByteHex(parts[1]) || strings.TrimSpace(parts[2]) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 30402 product coordinate"})
		return
	}
	merchPK := strings.ToLower(parts[1])
	coord := "30402:" + merchPK + ":" + parts[2]
	if nip98PK, hasNIP98 := auth.GetNIP98Pubkey(r.Context()); hasNIP98 && nip98PK != merchPK {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "NIP-98 authenticated pubkey does not match product merchant pubkey"})
		return
	}
	scope := strings.ToLower(strings.TrimSpace(body.FeedScope))
	if scope == "" {
		scope = "all"
	}

	// Enforce WoT safety floor & active listing check BEFORE minting or consuming any L402 boost payment
	if d.DB != nil {
		var wot float64
		var pStatus string
		if err := d.DB.QueryRow(r.Context(), `SELECT wot_score, policy_status FROM public.profiles WHERE pubkey = $1`, merchPK).Scan(&wot, &pStatus); err != nil || pStatus != "allowed" || wot < plPolicy.MinWoTForPlacement {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "merchant does not meet minimum Web of Trust requirement for placement boost"})
			return
		}
		var listingOK bool
		if err := d.DB.QueryRow(r.Context(), `
			SELECT EXISTS (
				SELECT 1 FROM public.marketplace_listings
				WHERE coordinate = $1 AND pubkey = $2 AND status = 'active' AND visibility <> 'hidden' AND policy_status = 'allowed'
			)`, coord, merchPK).Scan(&listingOK); err != nil || !listingOK {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "active allowed product listing not found for coordinate"})
			return
		}
	}

	boostPrice := plPolicy.PromotedSlots.BoostPriceSats
	if boostPrice <= 0 {
		boostPrice = 1000
	}

	d.gateCapabilityForActor("placement:boost", "placement_boost", boostPrice, merchPK)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
		hours := plPolicy.PromotedSlots.BoostDurationHours
		if hours <= 0 {
			hours = 24
		}
		label := plPolicy.PromotedSlots.DisclosureLabel
		if label == "" {
			label = "promoted"
		}
		paymentHash, _ := payments.GetSettledPaymentHash(r2.Context())
		var hashPtr *string
		if paymentHash != "" {
			hashPtr = &paymentHash
		}

		if d.DB != nil {
			_, err := d.DB.Exec(r2.Context(), `
				INSERT INTO public.paid_placements (
					target_coordinate, pubkey, feed_scope, placement_label, boost_multiplier,
					status, payment_hash, amount_sats_paid, starts_at, expires_at
				) VALUES (
					$1, $2, $3, $4, 1.25,
					'active', $5, $6, NOW(), NOW() + ($7 || ' hours')::interval
				)`, coord, merchPK, scope, label, hashPtr, boostPrice, strconv.Itoa(hours))
			if err != nil {
				writeJSON(w2, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		}

		writeJSON(w2, http.StatusCreated, map[string]any{
			"status":          "placement_active",
			"coordinate":      coord,
			"feed_scope":      scope,
			"placement_label": label,
			"duration_hours":  hours,
			"payment_hash":    paymentHash,
		})
	})).ServeHTTP(w, r)
}

func (d *Dependencies) handleProWoTExport(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	limit := clampLimit(r.URL.Query().Get("limit"), 100, 500)
	minWoT := parseFloatOr(r.URL.Query().Get("min_wot"), d.Cfg.MinDiscoverWoT)

	rows, err := d.DB.Query(r.Context(), `
		SELECT pubkey, npub, COALESCE(display_name, name, ''), nip05, wot_score, wot_rank,
		       wot_followers_count, merchant_shopping_ready, readiness_score
		FROM public.profiles
		WHERE policy_status = 'allowed' AND wot_score >= $1
		ORDER BY wot_score DESC, merchant_shopping_ready DESC, updated_at DESC
		LIMIT $2`, minWoT, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	var items []map[string]any
	for rows.Next() {
		var pk, name string
		var npub, nip05 *string
		var wot, readyScore float64
		var rank, followers int
		var ready bool
		if rows.Scan(&pk, &npub, &name, &nip05, &wot, &rank, &followers, &ready, &readyScore) == nil {
			items = append(items, map[string]any{
				"pubkey": pk, "npub": npub, "name": name, "nip05": nip05,
				"wot_score": wot, "wot_rank": rank, "followers": followers,
				"shopping_ready": ready, "readiness_score": readyScore,
			})
		}
	}
	grant, _ := r.Context().Value(accessGrantCtxKey).(string)
	writeJSON(w, http.StatusOK, map[string]any{"access_grant": grant, "count": len(items), "profiles": items})
}

func (d *Dependencies) handleProFirehose(w http.ResponseWriter, r *http.Request) {
	loc := ResolveShopperLocation(r)
	grant, _ := r.Context().Value(accessGrantCtxKey).(string)
	limit := clampLimit(r.URL.Query().Get("limit"), 100, 250)
	products := d.hydrateProductsWithFoundationRules(r.Context(), nil, "", "", loc.Country, d.Cfg.MinDiscoverWoT, limit)
	writeJSON(w, http.StatusOK, map[string]any{"access_grant": grant, "count": len(products), "products": products})
}
