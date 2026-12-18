package rules

import (
	"testing"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
)

func TestLoadJSONRulesetAndDeliveryRedaction(t *testing.T) {
	eng := NewEngine(&config.Config{
		MonetizationRulesPath: "../../config/monetization_rules.json",
	})
	snap, src := eng.Snapshot()
	if src != "json_file" || snap.RulesetID != "ace-default-v1" {
		t.Fatalf("expected ace-default-v1 loaded from json_file, got id=%s src=%s", snap.RulesetID, src)
	}

	pol, ok := eng.Capability("feed:custom:verified_ready")
	if !ok || pol.AccessMode != AccessAppOrL402 || pol.PriceSats != 15 {
		t.Fatalf("unexpected custom feed capability policy: %+v", pol)
	}

	sampleCards := []map[string]any{
		{
			"coordinate":          "30402:pk1:mug",
			"title":               "Stoneware Mug",
			"unilateral_checkout": true,
			"merchant_wot_score":  0.82,
			"brainstorm_tags":     []string{"ceramics"},
		},
		{
			"coordinate":          "30402:pk2:draft",
			"title":               "Unready Item",
			"unilateral_checkout": false,
			"merchant_wot_score":  0.82,
		},
	}

	// 1. Unpaid preview caller: filters unready item AND redacts merchant_wot_score + brainstorm_tags
	preview := eng.ApplyDeliveryRules(sampleCards, false, pol)
	if len(preview) != 1 {
		t.Fatalf("expected 1 shopping-ready card in preview, got %d", len(preview))
	}
	if _, leaked := preview[0]["merchant_wot_score"]; leaked {
		t.Fatalf("expected merchant_wot_score to be redacted for unpaid preview caller")
	}
	if preview[0]["placement"] != "organic" {
		t.Fatalf("expected organic placement annotation")
	}

	// 2. Paid L402 or entitled subscriber caller: receives full unredacted fields!
	full := eng.ApplyDeliveryRules(sampleCards, true, pol)
	if len(full) != 1 || full[0]["merchant_wot_score"] != 0.82 {
		t.Fatalf("expected entitled caller to receive unredacted merchant_wot_score, got %+v", full)
	}

	// 3. FreeMaxLimit=0 with PaidMaxLimit>0 MUST return 0 items for unpaid callers (not PaidMaxLimit!)
	firehosePol, ok := eng.Capability("feed:firehose")
	if !ok {
		t.Fatalf("expected feed:firehose policy")
	}
	if unpaidFirehose := eng.ApplyDeliveryRules(sampleCards, false, firehosePol); len(unpaidFirehose) != 0 {
		t.Fatalf("SECURITY FAILURE: unpaid caller received %d items when free_max_limit=0", len(unpaidFirehose))
	}

	// 4. RequireShoppingReady=true must reject cards missing unilateral_checkout / merchant_shopping_ready
	missingReadyCards := []map[string]any{{"coordinate": "30402:pk3:mystery", "merchant_wot_score": 0.90}}
	if got := eng.ApplyDeliveryRules(missingReadyCards, true, pol); len(got) != 0 {
		t.Fatalf("expected card missing shopping-readiness fields to be filtered out, got %+v", got)
	}

	// 5. Snapshot must return an isolated deep copy
	snap.Tiers["artisan"] = TierSpec{PriceSats: 1}
	if currentArtisan, _ := eng.Tier("artisan"); currentArtisan.PriceSats == 1 {
		t.Fatalf("mutating Snapshot() leaked into Engine internal state")
	}
}

func TestApplicationPoliciesIgnoreLegacySubscriptions(t *testing.T) {
	e := NewEngine(nil)
	if err := e.LoadFromJSON([]byte(`{
  "tiers":{"patron":{"entitled_capabilities":["*","feed:firehose","wot:export","wot:personal"]}},
  "capabilities":{
   "feed:firehose":{"enabled":true,"access_mode":"subscriber_or_l402","price_sats":25,"allowed_tiers":["patron"]},
   "feed:custom:private":{"enabled":true,"access_mode":"subscriber_only"},
   "feed:custom:broken":{"enabled":true,"access_mode":"app_or_l402"},
   "wot:export":{"enabled":false,"access_mode":"subscriber_or_l402","price_sats":10}
  }
 }`), "supabase_db"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"feed:firehose", "wot:export", "feed:custom:private", "feed:search", "merchant:profile"} {
		if e.tierOrCapsGrant("patron", []string{"*", key}, key, CapabilityPolicy{AllowedTiers: []string{"patron"}}, true) {
			t.Fatal("user grant authorized " + key)
		}
	}
	if p := e.ApplicationPolicy("feed:firehose", 0); p.AccessMode != AccessAppOrL402 || p.PriceSats != 25 || len(p.AllowedTiers) != 0 {
		t.Fatal(p)
	}
	if p := e.ApplicationPolicy("feed:custom:private", 0); p.AccessMode != AccessAppOnly {
		t.Fatal(p)
	}
	for _, key := range []string{"feed:custom:broken", "wot:export", "placement:boost", "subscription:artisan", "wot:personal"} {
		if e.ApplicationPolicy(key, 0).Enabled {
			t.Fatal("unexpected access: " + key)
		}
	}
	if !e.tierOrCapsGrant("artisan", []string{"wot:personal"}, "wot:personal", CapabilityPolicy{}, false) {
		t.Fatal("lost personal search")
	}
}
