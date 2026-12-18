package reconcile

import (
	"context"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

func TestMarketAdmissionFailsClosed(t *testing.T) {
	ctx := context.Background()
	market := nostr.Event{Kind: domain.KindEventMarket}
	if err := SaveRawAndReconcile(ctx, nil, nil, market, "conduit"); err == nil {
		t.Fatal("market accepted without a policy")
	}
	for _, kind := range []nostr.Kind{domain.KindMerchantBooth, domain.KindCalendarDate, domain.KindCalendarTime, domain.KindCalendarSeries, domain.KindDeletion} {
		if err := SaveRawAndReconcile(ctx, nil, nil, nostr.Event{Kind: kind}, "conduit"); err != nil {
			t.Fatalf("hosting check applied to %d: %v", kind, err)
		}
	}
	engine := rules.NewEngine(&config.Config{})
	r := NewReconciler(&config.Config{}, nil, engine)
	for _, pol := range []string{`{}`, `{"enabled":false,"access_mode":"subscriber_only","allowed_tiers":["artisan"]}`, `{"enabled":true,"access_mode":"public","allowed_tiers":["artisan"]}`, `{"enabled":true,"access_mode":"subscriber_only"}`} {
		if err := engine.LoadFromJSON([]byte(`{"capabilities":{"event:host":`+pol+`}}`), "test"); err != nil {
			t.Fatal(err)
		}
		if err := SaveRawAndReconcile(ctx, nil, r, market, "wss://other.example"); !IsPermanentRejection(err) {
			t.Fatalf("policy %s did not reject market: %v", pol, err)
		}
	}
}

func TestMarketTierLimits(t *testing.T) {
	engine := rules.NewEngine(&config.Config{})
	if err := engine.LoadFromFile("../../config/monetization_rules.json"); err != nil {
		t.Fatal(err)
	}
	file, _ := engine.Snapshot()
	for _, spec := range []rules.MonetizationRuleset{rules.DefaultRuleset(nil), file} {
		for _, tc := range []struct {
			tier                    string
			others, merchants, rate int
			want                    bool
		}{
			{"journeyman", 0, 0, 0, false},
			{"artisan", 0, 25, 0, true},
			{"artisan", 1, 1, 0, false},
			{"artisan", 0, 26, 0, false},
			{"artisan", 0, 1, 1, false},
			{"craftsman", 0, 1, 0, false},
			{"guildmaster", 1, 100, 500, true},
			{"guildmaster", 1, 101, 0, false},
			{"guildmaster", 2, 1, 0, false},
			{"patron", 2, 250, 500, true},
			{"patron", 2, 251, 0, false},
			{"patron", 3, 1, 0, false},
			{"unknown", 0, 0, 0, false},
		} {
			m := &domain.ParsedEventMarket{Status: "open", AdmittedPubkeys: make([]string, tc.merchants), CollectionRateBPS: tc.rate}
			if (marketUsage{otherOpen: tc.others}).allows(spec.Tiers[tc.tier], m) != tc.want {
				t.Errorf("wrong decision for %+v", tc)
			}
		}
	}
}

func TestMarketDowngrade(t *testing.T) {
	tier := rules.TierSpec{OpenMarketCap: 1, MerchantsPerMarketCap: 1}
	u := marketUsage{wasOpen: true, otherOpen: 1, merchants: []string{"a", "b", "c"}, rate: 100}
	m := &domain.ParsedEventMarket{Status: "open", AdmittedPubkeys: []string{"a", "b"}}
	if !u.allows(tier, m) {
		t.Fatal("cannot shrink roster")
	}
	m.AdmittedPubkeys[1] = "d"
	if u.allows(tier, m) {
		t.Fatal("substituted merchant while over quota")
	}
	m.AdmittedPubkeys = u.merchants
	m.CollectionRateBPS = 100
	m.Status = "closed"
	if !u.allows(tier, m) {
		t.Fatal("cannot close existing paid market")
	}
	m.Status = "open"
	if u.allows(tier, m) {
		t.Fatal("reopened commercial market")
	}
}
