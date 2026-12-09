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
			{"d", "ceramic-live:ep-12"},
			{"market", mkt.Coordinate},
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
