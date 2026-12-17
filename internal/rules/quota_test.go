package rules

import (
	"testing"
	"time"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
)

func TestEffectiveMerchantQuota(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	if tier, capVal := EffectiveMerchantQuota("free", 10, nil, 25, now); tier != "free" || capVal != 25 {
		t.Fatalf("expected legacy free profile cap=10 to resolve to (free, 25), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := EffectiveMerchantQuota("pro", 250, &past, 25, now); tier != "free" || capVal != 25 {
		t.Fatalf("expected expired pro profile to resolve to (free, 25), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := EffectiveMerchantQuota("pro", 250, &future, 25, now); tier != "pro" || capVal != 250 {
		t.Fatalf("expected active pro profile to preserve (pro, 250), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := EffectiveMerchantQuota("starter", 15, &future, 25, now); tier != "starter" || capVal != 15 {
		t.Fatalf("expected active paid tier with cap below free tier to preserve (starter, 15), got (%s, %d)", tier, capVal)
	}
	if tier, capVal := EffectiveMerchantQuota("restricted", 0, &future, 25, now); tier != "restricted" || capVal != 0 {
		t.Fatalf("expected active zero-cap paid tier to preserve (restricted, 0), got (%s, %d)", tier, capVal)
	}
	if tier, limit := EffectiveMerchantQuota("pro", 210, &now, 21, now); tier != "free" || limit != 21 {
		t.Fatalf("grant at expiry: %s %d", tier, limit)
	}
}

func TestListingQuotaDefaults(t *testing.T) {
	t.Setenv("FREE_TIER_LISTING_CAP", "")
	t.Setenv("PRO_TIER_LISTING_CAP", "")
	cfg := config.Load()
	engine := NewEngine(cfg)
	if err := engine.LoadFromFile("../../config/monetization_rules.json"); err != nil {
		t.Fatal(err)
	}
	file, _ := engine.Snapshot()
	for source, rs := range map[string]MonetizationRuleset{"json": file, "fallback": DefaultRuleset(nil), "environment": DefaultRuleset(cfg)} {
		for tier, want := range map[string]int{"free": 21, "pro": 210, "enterprise": 2100} {
			if got := rs.Tiers[tier].ActiveListingCap; got != want {
				t.Errorf("%s %s cap = %d, want %d", source, tier, got, want)
			}
		}
	}
}
