package rules

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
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
			if got.ActiveListingCap != want.cap || got.PriceSats != want.price || got.OpenMarketCap != want.markets || got.MerchantsPerMarketCap != want.merchants || got.CommercialHostingAllowed != want.fees || got.PlacementBoostMultiplier != 1.0 {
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

func TestGrantSubscriptionEntitlementRenewalStackingPostgres(t *testing.T) {
	if os.Getenv("CONDUIT_LIVE_SUPABASE_TEST") != "1" {
		t.Skip("requires isolated PostgreSQL with ACE migrations")
	}
	ctx := t.Context()
	cfg := config.Load()
	pool, err := db.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	eng := NewEngine(cfg)
	if err := eng.LoadFromFile("../../config/monetization_rules.json"); err != nil {
		t.Fatal(err)
	}

	pk := nostr.Generate().Public().Hex()
	defer pool.Exec(ctx, "DELETE FROM public.profiles WHERE pubkey=$1", pk)

	if _, err := eng.GrantSubscriptionEntitlement(ctx, pool, pk, "craftsman", "l402", ""); err != nil {
		t.Fatalf("initial purchase failed: %v", err)
	}
	var firstStart, firstEnd time.Time
	if err := pool.QueryRow(ctx, `SELECT starts_at, expires_at FROM private.active_grants WHERE pubkey=$1`, pk).Scan(&firstStart, &firstEnd); err != nil {
		t.Fatalf("read initial grant: %v", err)
	}

	// Early manual renewal on same tier extends expires_at by 30 days and preserves starts_at (§2.6).
	if _, err := eng.GrantSubscriptionEntitlement(ctx, pool, pk, "craftsman", "l402", ""); err != nil {
		t.Fatalf("early renewal failed: %v", err)
	}
	var secondStart, secondEnd time.Time
	if err := pool.QueryRow(ctx, `SELECT starts_at, expires_at FROM private.active_grants WHERE pubkey=$1`, pk).Scan(&secondStart, &secondEnd); err != nil {
		t.Fatalf("read renewed grant: %v", err)
	}
	if !secondStart.Equal(firstStart) {
		t.Fatalf("expected early renewal to preserve starts_at=%v, got %v", firstStart, secondStart)
	}
	if diff := secondEnd.Sub(firstEnd); diff < 29*24*time.Hour || diff > 31*24*time.Hour {
		t.Fatalf("expected early renewal to add ~30 days, got delta %v", diff)
	}

	// After expiry, a new purchase starts a fresh 30-day term from now (§2.6).
	if _, err := pool.Exec(ctx, `UPDATE public.subscriber_entitlements SET starts_at=now()-interval '60 days', expires_at=now()-interval '1 hour' WHERE pubkey=$1`, pk); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.GrantSubscriptionEntitlement(ctx, pool, pk, "craftsman", "l402", ""); err != nil {
		t.Fatalf("post-expiry purchase failed: %v", err)
	}
	var freshEnd time.Time
	if err := pool.QueryRow(ctx, `SELECT expires_at FROM private.active_grants WHERE pubkey=$1`, pk).Scan(&freshEnd); err != nil {
		t.Fatalf("read post-expiry grant: %v", err)
	}
	if remaining := time.Until(freshEnd); remaining < 29*24*time.Hour || remaining > 31*24*time.Hour {
		t.Fatalf("expected fresh ~30d term after expiry, got %v", remaining)
	}
}
