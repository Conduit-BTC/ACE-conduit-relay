package rules

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
)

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
		if len(rs.Tiers) != 5 {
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
