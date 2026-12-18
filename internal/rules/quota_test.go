package rules

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
)

func TestEffectiveMerchantQuota(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	if tier, capVal := EffectiveMerchantQuota("journeyman", 10, nil, 25, now); tier != "journeyman" || capVal != 25 {
		t.Fatalf("expected legacy free profile cap=10 to resolve to (journeyman, 25), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := EffectiveMerchantQuota("artisan", 250, &past, 25, now); tier != "journeyman" || capVal != 25 {
		t.Fatalf("expected expired artisan profile to resolve to (journeyman, 25), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := EffectiveMerchantQuota("artisan", 250, &future, 25, now); tier != "artisan" || capVal != 250 {
		t.Fatalf("expected active artisan profile to preserve (artisan, 250), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := EffectiveMerchantQuota("starter", 15, &future, 25, now); tier != "starter" || capVal != 15 {
		t.Fatalf("expected active paid tier with cap below free tier to preserve (starter, 15), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := EffectiveMerchantQuota("restricted", 0, &future, 25, now); tier != "restricted" || capVal != 0 {
		t.Fatalf("expected active zero-cap paid tier to preserve (restricted, 0), got (%s, %d)", tier, capVal)
	}
	if tier, limit := EffectiveMerchantQuota("artisan", 210, &now, 21, now); tier != "journeyman" || limit != 21 {
		t.Fatalf("grant at expiry: %s %d", tier, limit)
	}
}

func TestListingQuotaDefaults(t *testing.T) {
	t.Setenv("JOURNEYMAN_TIER_LISTING_CAP", "")
	t.Setenv("ARTISAN_TIER_LISTING_CAP", "")
	t.Setenv("ARTISAN_TIER_PRICE_SATS", "")
	cfg := config.Load()
	engine := NewEngine(cfg)
	if err := engine.LoadFromFile("../../config/monetization_rules.json"); err != nil {
		t.Fatal(err)
	}
	file, _ := engine.Snapshot()
	seed, err := os.ReadFile("../../supabase/seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(seed), "$json$")
	var template MonetizationRuleset
	if len(parts) != 3 || json.Unmarshal([]byte(parts[1]), &template) != nil {
		t.Fatal("invalid seed ruleset")
	}
	for source, rs := range map[string]MonetizationRuleset{"json": file, "seed": template, "fallback": DefaultRuleset(nil), "environment": DefaultRuleset(cfg)} {
		if len(rs.Tiers) != 5 || !slices.Equal(rs.Capabilities["event:host"].AllowedTiers, []string{"artisan", "guildmaster", "patron"}) {
			t.Errorf("%s: wrong tier or host catalog", source)
		}
		for _, want := range []struct {
			id                      string
			price                   int64
			cap, markets, merchants int
			fees                    bool
		}{
			{"journeyman", 0, 21, 0, 0, false},
			{"craftsman", 4200, 69, 0, 0, false},
			{"artisan", 11111, 210, 1, 25, false},
			{"guildmaster", 21000, 690, 2, 100, true},
			{"patron", 42000, 1200, 3, 250, true},
		} {
			got := rs.Tiers[want.id]
			if got.ActiveListingCap != want.cap || got.PriceSats != want.price || got.OpenMarketCap != want.markets || got.MerchantsPerMarketCap != want.merchants || got.CommercialHostingAllowed != want.fees {
				t.Errorf("%s %s: %#v", source, want.id, got)
			}
			policy := rs.Capabilities["subscription:"+want.id]
			if policy.Enabled != (want.price > 0) || policy.PriceSats != want.price {
				t.Errorf("%s %s: unexpected purchase policy", source, want.id)
			}
			var caps []string
			if want.price > 0 {
				caps = []string{"wot:personal"}
			}
			if !slices.Equal(got.EntitledCapabilities, caps) {
				t.Errorf("%s %s: unexpected rights %v", source, want.id, got.EntitledCapabilities)
			}
		}
	}
}
