package httpapi

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/auth"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/go-chi/chi/v5"
)

// handleMerchantProfile serves Enriched Merchant Profiles with sparse fieldset selection (`?fields=...`)
// so checkout can fetch `?fields=shipping,payment` without loading the entire store payload.
func (d *Dependencies) handleMerchantProfile(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	pubkey := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "pubkey")))
	if !nostr.IsValid32ByteHex(pubkey) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-char hex pubkey"})
		return
	}

	enriched := isEnrichedMerchantProfileRequest(r)
	fieldSet := parseFieldSet(r.URL.Query().Get("fields"))
	want := func(section string) bool {
		return len(fieldSet) == 0 || fieldSet[section]
	}

	var npub, name, displayName, about, picture, banner, website, nip05, lud16, linkedSocial *string
	var retPolicy, cancelPolicy, fulfillTerms *string
	var payPref string
	var nip05Ver, shopReady bool
	var cats, bsTags, areas, fulfillMethods []string
	var hoursBytes []byte
	var wotScore, readyScore float64
	var wotRank, wotFollowers int

	err := d.DB.QueryRow(r.Context(), `
		SELECT npub, name, display_name, about, picture, banner, website, nip05, nip05_verified,
		       lud16, payment_preference, linked_social_pubkey,
		       merchant_categories, brainstorm_tags, service_areas, supported_fulfillment,
		       return_policy, cancellation_policy, fulfillment_terms, opening_hours,
		       wot_score, wot_rank, wot_followers_count, merchant_shopping_ready, readiness_score
		FROM public.profiles
		WHERE pubkey = $1 AND policy_status = 'allowed'`, pubkey).
		Scan(
			&npub, &name, &displayName, &about, &picture, &banner, &website, &nip05, &nip05Ver,
			&lud16, &payPref, &linkedSocial,
			&cats, &bsTags, &areas, &fulfillMethods,
			&retPolicy, &cancelPolicy, &fulfillTerms, &hoursBytes,
			&wotScore, &wotRank, &wotFollowers, &shopReady, &readyScore,
		)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "merchant profile not found"})
		return
	}

	out := map[string]any{"pubkey": pubkey, "view": "basic"}
	if enriched {
		out["view"] = "enriched"
	}

	if want("profile") {
		prof := map[string]any{
			"npub":                  npub,
			"name":                  name,
			"display_name":          displayName,
			"about":                 about,
			"picture":               picture,
			"banner":                banner,
			"website":               website,
			"nip05":                 nip05,
			"nip05_verified":        nip05Ver,
			"linked_social_pubkey":  linkedSocial,
			"categories":            cats,
			"service_areas":         areas,
			"supported_fulfillment": fulfillMethods,
		}
		if enriched {
			prof["merchant_shopping_ready"] = shopReady
			prof["readiness_score"] = readyScore
		}
		out["profile"] = prof
	}
	if want("payment") || want("profile") {
		out["payment"] = map[string]any{
			"lud16":              lud16,
			"payment_preference": payPref,
		}
	}
	if enriched && want("readiness") {
		out["readiness"] = map[string]any{
			"merchant_shopping_ready": shopReady,
			"readiness_score":         readyScore,
		}
	}
	if enriched && want("wot") {
		out["wot"] = map[string]any{
			"score":           wotScore,
			"rank":            wotRank,
			"followers_count": wotFollowers,
			"observer_pubkey": d.Cfg.ConduitRootObserverPubkey,
		}
	}
	if want("policies") {
		out["policies"] = map[string]any{
			"return_policy":       retPolicy,
			"cancellation_policy": cancelPolicy,
			"fulfillment_terms":   fulfillTerms,
		}
	}
	if want("hours") {
		var hrs any
		_ = json.Unmarshal(hoursBytes, &hrs)
		out["opening_hours"] = hrs
	}
	if enriched && want("tags") {
		out["brainstorm_tags"] = bsTags
	}
	if want("shipping") {
		sRows, sErr := d.DB.Query(r.Context(), `
			SELECT coordinate, d_tag, title, service, base_price_amount, base_price_currency,
			       carrier, countries, regions, duration_min, duration_max, duration_unit, pickup_location, geohash,
			       constraints_json
			FROM public.shipping_options
			WHERE pubkey = $1 ORDER BY service ASC, base_price_amount ASC`, pubkey)
		var shipList []map[string]any
		if sErr == nil {
			for sRows.Next() {
				var coord, dTag, title, svc, curr string
				var price float64
				var carrier, pickupLoc, geo, durUnit *string
				var durMin, durMax *int
				var countries, regions []string
				var constraintsBytes []byte
				if sRows.Scan(&coord, &dTag, &title, &svc, &price, &curr, &carrier, &countries, &regions, &durMin, &durMax, &durUnit, &pickupLoc, &geo, &constraintsBytes) == nil {
					shipList = append(shipList, buildMerchantShippingOptionItem(
						coord, dTag, title, svc, price, curr, carrier, countries, regions,
						durMin, durMax, durUnit, pickupLoc, geo, constraintsBytes,
					))
				}
			}
			sRows.Close()
		}
		out["shipping_options"] = shipList
	}
	if enriched && want("events") {
		eRows, eErr := d.DB.Query(r.Context(), `
			SELECT mb.market_coordinate, em.title, mb.occurrence_coordinate, occ.start_ts, occ.end_ts, occ.location, mb.handoff_mode, mb.pickup_label
			FROM public.merchant_booths mb
			JOIN public.event_markets em ON em.coordinate = mb.market_coordinate
			JOIN public.calendar_occurrences occ ON occ.coordinate = mb.occurrence_coordinate
			WHERE mb.merchant_pubkey = $1 AND mb.status = 'accepted' AND mb.terms_valid = TRUE
			ORDER BY occ.start_ts DESC LIMIT 20`, pubkey)
		var appearances []map[string]any
		if eErr == nil {
			for eRows.Next() {
				var mktCoord, mktTitle, occCoord, locStr string
				var sTS, eTS, handoff, pLabel any
				if eRows.Scan(&mktCoord, &mktTitle, &occCoord, &sTS, &eTS, &locStr, &handoff, &pLabel) == nil {
					appearances = append(appearances, map[string]any{
						"market_coordinate":     mktCoord,
						"market_title":          mktTitle,
						"occurrence_coordinate": occCoord,
						"start_ts":              sTS,
						"end_ts":                eTS,
						"location":              locStr,
						"handoff_mode":          handoff,
						"pickup_label":          pLabel,
					})
				}
			}
			eRows.Close()
		}
		out["event_appearances"] = appearances
	}
	if enriched && want("social") {
		var likes, comments, reposts, zaps int
		var zapSats int64
		_ = d.DB.QueryRow(r.Context(), `
			SELECT likes_count, comments_count, reposts_count, zaps_count, zaps_sats_total
			FROM public.social_signals WHERE target_key = $1`, pubkey).
			Scan(&likes, &comments, &reposts, &zaps, &zapSats)
		out["social_signals"] = map[string]any{
			"likes": likes, "comments": comments, "reposts": reposts, "zaps": zaps, "zap_sats": zapSats,
		}
	}

	writeJSON(w, http.StatusOK, out)
}

// handlePublishMerchantTag accepts a user-signed NIP-32 `kind: 1985` event to enrich store/product tags
// inside Conduit and relays it upstream to Brainstorm's tag relays.
func (d *Dependencies) handlePublishMerchantTag(w http.ResponseWriter, r *http.Request) {
	targetPK := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "pubkey")))
	if !nostr.IsValid32ByteHex(targetPK) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-char hex merchant pubkey"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var ev nostr.Event
	if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected signed NIP-32 kind:1985 event json (<=64KB)"})
		return
	}
	maxTags := 200
	if d.Cfg.MaxEventTags > 0 {
		maxTags = d.Cfg.MaxEventTags
	}
	if ev.Kind != domain.KindLabel || len(ev.Tags) > maxTags || len(ev.Content) > 64*1024 || !ev.CheckID() || !ev.VerifySignature() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid kind:1985 signature or excessive tags"})
		return
	}
	nowUnix := time.Now().Unix()
	if int64(ev.CreatedAt) > nowUnix+600 || int64(ev.CreatedAt) < nowUnix-365*86400 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind:1985 event timestamp out of acceptable range"})
		return
	}
	var hasLabel bool
	for _, t := range ev.Tags {
		if len(t) > 16 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tag tuple exceeds maximum element count"})
			return
		}
		for _, elem := range t {
			if len(elem) > 4096 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tag element exceeds 4096 bytes"})
				return
			}
		}
		if len(t) >= 2 && t[0] == "l" {
			lbl := strings.TrimSpace(t[1])
			if lbl != "" && len(lbl) <= 64 {
				hasLabel = true
			}
		}
	}
	if !hasLabel {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind:1985 event requires a non-empty l tag (<=64 chars)"})
		return
	}
	if nip98PK, ok := auth.GetNIP98Pubkey(r.Context()); ok && nip98PK != ev.PubKey.Hex() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "NIP-98 signer must match kind:1985 event author"})
		return
	}
	pTag := ev.Tags.Find("p")
	if len(pTag) < 2 || strings.ToLower(pTag[1]) != targetPK {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind:1985 p tag must match target merchant pubkey"})
		return
	}
	if d.DB != nil {
		var authorStatus string
		if d.DB.QueryRow(r.Context(), `SELECT policy_status FROM public.profiles WHERE pubkey = $1`, ev.PubKey.Hex()).Scan(&authorStatus) == nil && authorStatus == "blocked" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "account suspended under ACE Relay marketplace policy"})
			return
		}
	}
	if d.Store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "event store unavailable"})
		return
	}

	if err := d.Store.SaveEvent(r.Context(), ev); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	relayed := false
	if d.BS != nil {
		relayed = d.BS.RelayTagToBrainstorm(r.Context(), ev)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"status":                "stored",
		"event_id":              ev.ID.Hex(),
		"relayed_to_brainstorm": relayed,
	})
}

func (d *Dependencies) handleMerchantTelemetry(w http.ResponseWriter, r *http.Request) {
	if d.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
		return
	}
	pubkey, _ := auth.GetNIP98Pubkey(r.Context())

	var hasActiveGrant, commercialHosting bool
	var grantTier, grantSource, policyStatus, role string
	var subExp *time.Time
	var grantListingCap, openMarketCap, merchantsPerMarketCap int
	var activeCount, readyCount, openMarketsCount int
	var wotScore, readyScore float64
	var hasProf, hasLud16, hasShip, shopReady bool
	var entitledCaps []string

	err := d.DB.QueryRow(r.Context(), `
		SELECT g.pubkey IS NOT NULL,
		       COALESCE(g.tier,''), COALESCE(g.source,''), g.expires_at,
		       COALESCE(g.active_listing_cap,0), COALESCE(g.open_market_cap,0),
		       COALESCE(g.merchants_per_market_cap,0), COALESCE(g.commercial_hosting_allowed,FALSE),
		       COALESCE(g.entitled_capabilities,'{}'::text[]),
		       p.wot_score, p.policy_status, p.role, p.readiness_score,
		       p.has_complete_profile, p.has_valid_lud16, p.has_shipping_or_pickup, p.merchant_shopping_ready,
		       (SELECT COUNT(*) FROM public.marketplace_listings ml WHERE ml.pubkey = p.pubkey AND ml.status = 'active'),
		       (SELECT COUNT(*) FROM public.marketplace_listings ml WHERE ml.pubkey = p.pubkey AND ml.status = 'active' AND ml.product_shopping_ready = TRUE),
		       (SELECT COUNT(*) FROM public.event_markets em WHERE em.organizer_pubkey = p.pubkey AND em.status = 'open')
		FROM public.profiles p LEFT JOIN private.active_grants g ON g.pubkey=p.pubkey
		WHERE p.pubkey = $1`, pubkey).
		Scan(&hasActiveGrant, &grantTier, &grantSource, &subExp,
			&grantListingCap, &openMarketCap, &merchantsPerMarketCap, &commercialHosting, &entitledCaps,
			&wotScore, &policyStatus, &role, &readyScore,
			&hasProf, &hasLud16, &hasShip, &shopReady,
			&activeCount, &readyCount, &openMarketsCount)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "profile not yet indexed on relay"})
		return
	}
	if entitledCaps == nil {
		entitledCaps = []string{}
	}

	wotEligible := policyStatus != "blocked" && (role == "admin" || wotScore >= d.Cfg.MinPublishWoT)
	publishEligible := policyStatus != "blocked" && (hasActiveGrant || wotEligible)
	tier := "none"
	capLimit := 0
	if hasActiveGrant {
		tier = grantTier
		capLimit = grantListingCap
	} else if wotEligible {
		tier = "journeyman"
		capLimit = d.Cfg.JourneymanTierListingCap
	}
	remainingSlots := max(0, capLimit-activeCount)

	writeJSON(w, http.StatusOK, map[string]any{
		"pubkey": pubkey,
		"subscription": map[string]any{
			"tier":                       tier,
			"source":                     grantSource,
			"has_active_grant":           hasActiveGrant,
			"expires_at":                 subExp,
			"active_listings":            activeCount,
			"active_listing_cap":         capLimit,
			"remaining_listing_slots":    remainingSlots,
			"open_markets":               openMarketsCount,
			"open_market_cap":            openMarketCap,
			"merchants_per_market_cap":   merchantsPerMarketCap,
			"commercial_hosting_allowed": commercialHosting,
			"entitled_capabilities":      entitledCaps,
			"personal_wot_search":        slices.Contains(entitledCaps, "wot:personal"),
		},
		"shopping_readiness": map[string]any{
			"merchant_shopping_ready": shopReady,
			"readiness_score":         readyScore,
			"has_complete_profile":    hasProf,
			"has_valid_lud16":         hasLud16,
			"has_shipping_or_pickup":  hasShip,
			"ready_listings_count":    readyCount,
		},
		"visibility_health": map[string]any{
			"wot_score":              wotScore,
			"wot_eligible":           wotEligible,
			"publish_eligible":       publishEligible,
			"discover_feed_eligible": wotScore >= d.Cfg.MinDiscoverWoT,
		},
	})
}

func buildMerchantShippingOptionItem(
	coord, dTag, title, svc string,
	price float64,
	curr string,
	carrier *string,
	countries, regions []string,
	durMin, durMax *int,
	durUnit, pickupLoc, geo *string,
	constraintsBytes []byte,
) map[string]any {
	var constraints map[string]any
	if len(constraintsBytes) > 0 {
		_ = json.Unmarshal(constraintsBytes, &constraints)
	}

	pricingMode := "flat"
	var basePrice any = price
	var shippingPolicy map[string]any

	if len(constraints) > 0 {
		if pm, ok := constraints["pricing_mode"].(string); ok && pm == "calculated" {
			pricingMode = "calculated"
			basePrice = nil
		} else if _, hasPolicy := constraints["conduit_shipping_policy"]; hasPolicy {
			if pm, _ := constraints["pricing_mode"].(string); pm != "flat" && price == 0 {
				pricingMode = "calculated"
				basePrice = nil
			}
		}
		if rawPolicy, ok := constraints["conduit_shipping_policy"].([]any); ok && len(rawPolicy) >= 2 {
			if jsonStr, ok := rawPolicy[1].(string); ok {
				var parsed map[string]any
				if json.Unmarshal([]byte(jsonStr), &parsed) == nil && parsed != nil {
					shippingPolicy = parsed
				}
			}
		}
	}

	item := map[string]any{
		"coordinate":      coord,
		"d_tag":           dTag,
		"title":           title,
		"service":         svc,
		"pricing_mode":    pricingMode,
		"base_price":      basePrice,
		"currency":        curr,
		"carrier":         carrier,
		"countries":       countries,
		"regions":         regions,
		"duration_min":    durMin,
		"duration_max":    durMax,
		"duration_unit":   durUnit,
		"pickup_location": pickupLoc,
		"geohash":         geo,
	}
	if len(constraints) > 0 {
		item["constraints"] = constraints
	}
	if shippingPolicy != nil {
		item["shipping_policy"] = shippingPolicy
	}
	return item
}
