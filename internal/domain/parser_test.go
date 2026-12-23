package domain

import (
	"testing"

	"fiatjaf.com/nostr"
)

func TestComputeEventTermsHash_PruneSafeInvariance(t *testing.T) {
	h1 := ComputeEventTermsHash(1795651200, 1795654800, "https://live.conduit.market/ep12", "split", "optional", 500)
	h2 := ComputeEventTermsHash(1795651200, 1795654800, "https://live.conduit.market/ep12", "split", "optional", 500)
	if h1 != h2 || len(h1) != 64 {
		t.Fatalf("expected deterministic 64-hex sha256, got %q vs %q", h1, h2)
	}

	// Changing fee rate or schedule invalidates terms_hash
	hChangedFee := ComputeEventTermsHash(1795651200, 1795654800, "https://live.conduit.market/ep12", "split", "optional", 1000)
	if h1 == hChangedFee {
		t.Fatalf("expected changed fee rate_bps to produce distinct terms_hash")
	}
}

func TestParseProductListing_ShoppingReadiness(t *testing.T) {
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)

	ev := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindProductListing,
		Tags: nostr.Tags{
			{"d", "stoneware-mug"},
			{"title", "Hand-Thrown Stoneware Mug"},
			{"type", "simple", "physical"},
			{"price", "30.00", "USD"},
			{"stock", "70"},
			{"image", "https://blossom.conduit.market/mug1.jpg", "1024x1024", "1"},
			{"weight", "450", "g"},
			{"shipping_option", "30406:" + pk.Hex() + ":standard", "0"},
			{"t", "ceramics"},
		},
		Content: "Hand-thrown stoneware mug.",
	}
	_ = ev.Sign(sk)

	parsed, err := ParseProductListing(ev)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !parsed.HasImages || !parsed.HasValidVariants || !parsed.HasValidFulfillment {
		t.Fatalf("expected physical product with image, weight, and shipping_option to be shopping ready: %+v", parsed)
	}
	if parsed.ReadinessScore < 0.99 {
		t.Fatalf("expected full readiness score 1.0, got %f", parsed.ReadinessScore)
	}
}

func TestParseThreeLayerEventMarkets(t *testing.T) {
	orgSK := nostr.Generate()
	orgPK := nostr.GetPublicKey(orgSK)
	merchSK := nostr.Generate()
	merchPK := nostr.GetPublicKey(merchSK)

	termsHash := ComputeEventTermsHash(1795651200, 1795654800, "Austin Craft Hall", "split", "optional", 500)

	mktEv := nostr.Event{
		PubKey:    orgPK,
		CreatedAt: nostr.Now(),
		Kind:      KindEventMarket,
		Tags: nostr.Tags{
			{"d", "ceramic-live"},
			{"title", "Ceramic Live Market"},
			{"status", "open"},
			{"schedule", "31923:" + orgPK.Hex() + ":ep-12"},
			{"a", "31923:" + orgPK.Hex() + ":ep-12"},
			{"collection", "split", "optional", "500", "5% atomic split fee"},
			{"merchant", merchPK.Hex(), "merchant_present", "Booth A4"},
		},
		Content: "Weekly pottery livestream & pickup market",
	}
	_ = mktEv.Sign(orgSK)

	mkt, err := ParseEventMarket(mktEv)
	if err != nil {
		t.Fatalf("ParseEventMarket error: %v", err)
	}
	if mkt.CollectionMode != "split" || mkt.CollectionRateBPS != 500 || len(mkt.AdmittedPubkeys) != 1 {
		t.Fatalf("unexpected parsed market: %+v", mkt)
	}

	boothEv := nostr.Event{
		PubKey:    merchPK,
		CreatedAt: nostr.Now(),
		Kind:      KindMerchantBooth,
		Tags: nostr.Tags{
			{"d", MerchantBoothDTag(mkt.Coordinate, "31923:"+orgPK.Hex()+":ep-12")},
			{"market", mkt.Coordinate},
			{"a", mkt.Coordinate},
			{"a", "31923:" + orgPK.Hex() + ":ep-12"},
			{"occurrence", "31923:" + orgPK.Hex() + ":ep-12"},
			{"terms_hash", termsHash},
			{"status", "accepted"},
			{"handoff", "merchant_present", "Booth A4"},
			{"collection", "split", "optional", "500", "5% atomic split fee"},
			{"item", "30402:" + merchPK.Hex() + ":stoneware-mug", "20", "24.00", "USD"},
			{"item", "30402:" + merchPK.Hex() + ":teapot", "5"}, // Inherits base 30402 price
		},
		Content: "Episode 12 booth",
	}
	_ = boothEv.Sign(merchSK)

	booth, err := ParseMerchantBooth(boothEv)
	if err != nil {
		t.Fatalf("ParseMerchantBooth error: %v", err)
	}
	if len(booth.Offers) != 2 {
		t.Fatalf("expected 2 booth SKU offers, got %d", len(booth.Offers))
	}
	if booth.Offers[0].OverridePriceAmount == nil || *booth.Offers[0].OverridePriceAmount != 24.0 {
		t.Fatalf("expected first SKU override price 24.00 USD")
	}
	if booth.Offers[1].OverridePriceAmount != nil {
		t.Fatalf("expected second SKU to inherit base price (nil override)")
	}
}

func TestParserHardening_FirstDTagDuplicateBoothSKUAndNumericBounds(t *testing.T) {
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)

	// 1. Multiple "d" tags must pick the FIRST "d" tag verbatim across ExtractIndexedTagValues and ParseProductListing,
	//    and " existing-d " must remain distinct from "existing-d" per NIP-01 addressable identity
	multiDEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindProductListing,
		Tags: nostr.Tags{
			{"d", " existing-d "},
			{"d", "sneaky-second-d"},
			{"title", "Mug"},
			{"price", "10", "SAT"},
			{"visibility", "hidden"},
			{"status", "active"},
		},
	}
	_ = multiDEv.Sign(sk)
	idxD, _ := ExtractIndexedTagValues(multiDEv.Tags)
	parsed, err := ParseProductListing(multiDEv)
	if err != nil {
		t.Fatalf("unexpected ParseProductListing error: %v", err)
	}
	if idxD != " existing-d " || parsed.DTag != " existing-d " {
		t.Fatalf("expected verbatim first d-tag \" existing-d \", got indexed=%q parsed=%q", idxD, parsed.DTag)
	}
	cleanDEv := multiDEv
	cleanDEv.Tags = nostr.Tags{{"d", "existing-d"}, {"title", "Mug"}, {"price", "10", "SAT"}}
	_ = cleanDEv.Sign(sk)
	parsedClean, err := ParseProductListing(cleanDEv)
	if err != nil || parsedClean.Coordinate == parsed.Coordinate {
		t.Fatalf("expected whitespace-distinct d-tags to produce distinct coordinates: %q vs %q", parsed.Coordinate, parsedClean.Coordinate)
	}
	if parsed.Status != "hidden" {
		t.Fatalf("expected visibility=hidden to force status=hidden regardless of tag order, got %q", parsed.Status)
	}

	// 2. NaN and +Inf prices must be rejected
	for _, badPrice := range []string{"NaN", "+Inf", "Inf", "-1", "1e50"} {
		badEv := nostr.Event{
			PubKey:    pk,
			CreatedAt: nostr.Now(),
			Kind:      KindProductListing,
			Tags: nostr.Tags{
				{"d", "bad"},
				{"title", "Bad Price"},
				{"price", badPrice, "SAT"},
			},
		}
		_ = badEv.Sign(sk)
		if _, err := ParseProductListing(badEv); err == nil {
			t.Fatalf("expected price %q to be rejected", badPrice)
		}
	}

	// 3. Duplicate SKU rows in kind:30410 booth must invalidate the duplicated SKU offer per spec
	termsHash := ComputeEventTermsHash(1795651200, 1795654800, "Hall", "direct", "optional", 0)
	dupBoothEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindMerchantBooth,
		Tags: nostr.Tags{
			{"d", MerchantBoothDTag("30409:"+pk.Hex()+":mkt", "31923:"+pk.Hex()+":occ")},
			{"market", "30409:" + pk.Hex() + ":mkt"},
			{"a", "30409:" + pk.Hex() + ":mkt"},
			{"a", "31923:" + pk.Hex() + ":occ"},
			{"status", "accepted"},
			{"occurrence", "31923:" + pk.Hex() + ":occ"},
			{"terms_hash", termsHash},
			{"item", "30402:" + pk.Hex() + ":dup-sku", "10", "20.00", "USD"},
			{"item", "30402:" + pk.Hex() + ":dup-sku", "5", "15.00", "USD"},
			{"item", "30402:" + pk.Hex() + ":clean-sku", "3"},
		},
	}
	_ = dupBoothEv.Sign(sk)
	booth, err := ParseMerchantBooth(dupBoothEv)
	if err != nil {
		t.Fatalf("unexpected ParseMerchantBooth error: %v", err)
	}
	if len(booth.Offers) != 1 || booth.Offers[0].ProductCoordinate != "30402:"+pk.Hex()+":clean-sku" {
		t.Fatalf("expected duplicate SKU offer to be excluded and clean SKU retained, got %+v", booth.Offers)
	}

	// 4. Out-of-bounds collection rate_bps and invalid shipping duration unit must be rejected upfront
	badMktEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindEventMarket,
		Tags: nostr.Tags{
			{"d", "mkt"},
			{"title", "Bad BPS Market"},
			{"schedule", "31923:" + pk.Hex() + ":occ"},
			{"collection", "split", "optional", "50000", "500% invalid"},
		},
	}
	_ = badMktEv.Sign(sk)
	if _, err := ParseEventMarket(badMktEv); err == nil {
		t.Fatalf("expected rate_bps > 10000 to be rejected")
	}

	badShipEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "ship"},
			{"title", "Bad Unit"},
			{"price", "5", "USD"},
			{"duration", "2", "5", "YEARS"},
		},
	}
	_ = badShipEv.Sign(sk)
	if _, err := ParseShippingOption(badShipEv); err == nil {
		t.Fatalf("expected invalid shipping duration unit to be rejected")
	}

	// 5. Conduit weight-table shipping policy (kind:30406) without a top-level price tag must parse cleanly
	policyShipEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "conduit-shipping-policy"},
			{"title", "Standard shipping"},
			{"country", "US", "CA"},
			{"service", "standard"},
			{"conduit_shipping_policy", "2", `{"version":2,"title":"Standard shipping","originCountry":"US","currency":"SATS","domestic":{"rules":[{"country":"US","bands":[{"maxWeightGrams":5000,"priceMinor":5000}]}]}}`},
		},
		Content: "Standard shipping.",
	}
	_ = policyShipEv.Sign(sk)
	parsedPolicy, err := ParseShippingOption(policyShipEv)
	if err != nil {
		t.Fatalf("expected conduit_shipping_policy kind:30406 without price tag to parse, got %v", err)
	}
	if parsedPolicy.BasePriceCurrency != "SATS" || len(parsedPolicy.Countries) != 2 {
		t.Fatalf("unexpected parsed shipping policy: %+v", parsedPolicy)
	}
	if parsedPolicy.HasFlatPrice || parsedPolicy.Constraints["pricing_mode"] != "calculated" {
		t.Fatalf("expected policy-only shipping option to have HasFlatPrice=false and pricing_mode=calculated, got HasFlatPrice=%v mode=%v",
			parsedPolicy.HasFlatPrice, parsedPolicy.Constraints["pricing_mode"])
	}

	freeFlatShipEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "free-flat"},
			{"title", "Free local pickup"},
			{"price", "0", "SATS"},
			{"country", "US", "us", "CA", "CA"},
		},
	}
	_ = freeFlatShipEv.Sign(sk)
	parsedFreeFlat, err := ParseShippingOption(freeFlatShipEv)
	if err != nil {
		t.Fatalf("expected explicit free flat shipping to parse, got %v", err)
	}
	if !parsedFreeFlat.HasFlatPrice || parsedFreeFlat.BasePriceAmount != 0 || len(parsedFreeFlat.Countries) != 2 {
		t.Fatalf("unexpected explicit free flat shipping: %+v", parsedFreeFlat)
	}

	// 5b. Policy-only US domestic shipping WITHOUT a separate country tag must project ["US"], NOT worldwide
	jsonOnlyUSPolicy := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "us-only-policy"},
			{"title", "US Domestic Weight Table"},
			{"conduit_shipping_policy", "2", `{"version":2,"originCountry":"US","currency":"SATS","domestic":{"rules":[{"country":"US","bands":[{"maxWeightGrams":5000,"priceMinor":5000}]}]}}`},
		},
	}
	_ = jsonOnlyUSPolicy.Sign(sk)
	parsedUSOnly, err := ParseShippingOption(jsonOnlyUSPolicy)
	if err != nil {
		t.Fatalf("expected US-only JSON policy to parse, got %v", err)
	}
	if len(parsedUSOnly.Countries) != 1 || parsedUSOnly.Countries[0] != "US" || parsedUSOnly.Constraints["destination_scope"] != "countries" {
		t.Fatalf("expected US-only JSON policy to project Countries=[US] and destination_scope=countries, got countries=%v scope=%v",
			parsedUSOnly.Countries, parsedUSOnly.Constraints["destination_scope"])
	}

	// 5c. Policy with explicit international fallback marks destination_scope=worldwide
	worldwidePolicy := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "worldwide-policy"},
			{"title", "Global Weight Table"},
			{"conduit_shipping_policy", "2", `{"version":2,"originCountry":"US","currency":"SATS","domestic":{"rules":[{"country":"US","bands":[{"maxWeightGrams":5000,"priceMinor":5000}]}]},"international":{"enabled":true,"fallback":{"enabled":true,"bands":[{"maxWeightGrams":5000,"priceMinor":20000}]}}}`},
		},
	}
	_ = worldwidePolicy.Sign(sk)
	parsedWW, err := ParseShippingOption(worldwidePolicy)
	if err != nil {
		t.Fatalf("expected worldwide JSON policy to parse, got %v", err)
	}
	if parsedWW.Constraints["destination_scope"] != "worldwide" {
		t.Fatalf("expected worldwide policy destination_scope=worldwide, got %v", parsedWW.Constraints["destination_scope"])
	}

	// 5d. Policy without any destination rules marks destination_scope=unresolved (not worldwide)
	emptyDestPolicy := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "empty-dest-policy"},
			{"title", "Draft Weight Table"},
			{"conduit_shipping_policy", "2", `{"version":2,"currency":"SATS"}`},
		},
	}
	_ = emptyDestPolicy.Sign(sk)
	parsedEmptyDest, err := ParseShippingOption(emptyDestPolicy)
	if err != nil {
		t.Fatalf("expected empty-destination JSON policy to parse, got %v", err)
	}
	if len(parsedEmptyDest.Countries) != 0 || parsedEmptyDest.Constraints["destination_scope"] != "unresolved" {
		t.Fatalf("expected empty-destination policy to have destination_scope=unresolved, got countries=%v scope=%v",
			parsedEmptyDest.Countries, parsedEmptyDest.Constraints["destination_scope"])
	}

	// 5e. Region-only policy (regions: ["US-TX"], no countries) projects parent country ["US"]
	regionOnlyPolicy := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "tx-only-policy"},
			{"title", "Texas Regional Table"},
			{"conduit_shipping_policy", "2", `{"version":2,"currency":"SATS","rules":[{"regions":["US-TX"],"bands":[{"maxWeightGrams":5000,"priceMinor":3500}]}]}`},
		},
	}
	_ = regionOnlyPolicy.Sign(sk)
	parsedRegionOnly, err := ParseShippingOption(regionOnlyPolicy)
	if err != nil {
		t.Fatalf("expected region-only JSON policy to parse, got %v", err)
	}
	if len(parsedRegionOnly.Countries) != 1 || parsedRegionOnly.Countries[0] != "US" || parsedRegionOnly.Constraints["destination_scope"] != "countries" {
		t.Fatalf("expected region-only policy to project Countries=[US] and destination_scope=countries, got countries=%v scope=%v",
			parsedRegionOnly.Countries, parsedRegionOnly.Constraints["destination_scope"])
	}

	// 5f. Disabled domestic shipping + priced international fallback + CA tag marks international_only (excludes origin US)
	intlOnlyPolicy := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "intl-only-policy"},
			{"title", "International Export Only"},
			{"country", "CA"},
			{"conduit_shipping_policy", "2", `{"version":2,"originCountry":"US","currency":"SATS","domestic":{"enabled":false,"rules":[{"country":"US","bands":[{"maxWeightGrams":5000,"priceMinor":5000}]}]},"international":{"enabled":true,"countries":["CA"],"fallback":{"enabled":true,"bands":[{"maxWeightGrams":5000,"priceMinor":22000}]}}}`},
		},
	}
	_ = intlOnlyPolicy.Sign(sk)
	parsedIntlOnly, err := ParseShippingOption(intlOnlyPolicy)
	if err != nil {
		t.Fatalf("expected international-only JSON policy to parse, got %v", err)
	}
	if parsedIntlOnly.Constraints["destination_scope"] != "international_only" || parsedIntlOnly.Constraints["origin_country"] != "US" {
		t.Fatalf("expected disabled-domestic + intl-fallback policy to have destination_scope=international_only and origin_country=US, got scope=%v origin=%v",
			parsedIntlOnly.Constraints["destination_scope"], parsedIntlOnly.Constraints["origin_country"])
	}

	badPolicyShipEv := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      KindShippingOption,
		Tags: nostr.Tags{
			{"d", "conduit-shipping-policy"},
			{"title", "Broken policy"},
			{"conduit_shipping_policy", "2", `{not-json`},
		},
	}
	_ = badPolicyShipEv.Sign(sk)
	if _, err := ParseShippingOption(badPolicyShipEv); err == nil {
		t.Fatalf("expected malformed conduit_shipping_policy JSON to be rejected")
	}
}
