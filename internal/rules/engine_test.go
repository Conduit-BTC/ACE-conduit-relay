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
	if !ok || pol.AccessMode != AccessSubscriberOrL402 || pol.PriceSats != 15 {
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
