package rules

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
)

const managedFixture = "../../docs/contracts/turnkey_account_grants.json"

func TestManagedGrantContract(t *testing.T) {
	raw, err := os.ReadFile(managedFixture)
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(nil)
	for _, input := range [][]byte{raw, []byte(`{"account_catalog":{},"monetization_rules":{}}`)} {
		if err := e.LoadFromJSON(input, "test"); err == nil {
			t.Fatal("loaded account offers as purchasable rules")
		}
	}
	if _, ok := e.Tier("artisan"); !ok {
		t.Fatal("invalid input replaced relay rules")
	}
	if _, err := e.GrantSubscriptionEntitlement(t.Context(), nil, "", "artisan", "turnkey_account", ""); err == nil {
		t.Fatal("external grant used checkout")
	}
	type grant struct {
		Role      string
		Count     int
		Markets   int      `json:"open_market_cap"`
		Merchants int      `json:"merchants_per_market_cap"`
		Fees      bool     `json:"commercial_hosting_allowed"`
		Boost     float64  `json:"placement_boost"`
		Cap       int      `json:"active_listing_cap"`
		Rights    []string `json:"entitled_capabilities"`
	}
	var catalog struct {
		Source string
		Offers map[string]struct {
			Grants []grant
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&catalog); err != nil {
		t.Fatal(err)
	}
	wot := []string{"wot:personal"}
	owner := grant{"owner", 1, 0, 0, false, 1, 21, wot}
	expected := map[string][]grant{
		"explorer":     {owner, {"store", 1, 0, 0, false, 1, 42, wot}},
		"pioneer":      {owner, {"store", 1, 1, 25, false, 1, 210, wot}},
		"pioneer_plus": {owner, {"store", 1, 1, 25, false, 1, 420, wot}},
		"renaissance":  {owner, {"store", 3, 2, 100, true, 1, 690, wot}, {"assigned_team_member", 2, 0, 0, false, 1, 21, wot}},
	}
	if catalog.Source != "turnkey_account" || len(catalog.Offers) != len(expected) {
		t.Fatal("invalid managed catalog")
	}
	for name, want := range expected {
		offer := catalog.Offers[name]
		if !reflect.DeepEqual(offer.Grants, want) {
			t.Errorf("%s: unexpected grants %+v", name, offer.Grants)
		}
	}
}

// Run on a disposable database with the account-source and catalog migrations.
func TestReplaceGrantBothDirectionsPostgres(t *testing.T) {
	if os.Getenv("CONDUIT_LIVE_SUPABASE_TEST") != "1" {
		t.Skip("requires isolated PostgreSQL with ACE migrations")
	}
	ctx := t.Context()
	pool, err := db.NewPool(ctx, config.Load())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pk := nostr.Generate().Public().Hex()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, pk); err != nil {
			t.Fatal(err)
		}
	}
	defer exec("DELETE FROM public.profiles WHERE pubkey=$1")
	check := func(condition string) {
		t.Helper()
		var ok bool
		err := pool.QueryRow(ctx, "SELECT count(*)=1 AND bool_and("+condition+") FROM private.active_grants WHERE pubkey=$1", pk).Scan(&ok)
		if err != nil || !ok {
			t.Fatalf("expected %s: %v", condition, err)
		}
	}
	// A managed plan change replaces the same store's full grant.
	exec(`SELECT private.replace_grant($1,'pioneer','turnkey_account','account-a',NULL,
	    now(),now()+interval '1 year',210,1,25,false,ARRAY['wot:personal'],1)`)
	check("tier='pioneer' AND active_listing_cap=210")
	exec(`SELECT private.replace_grant($1,'pioneer_plus','turnkey_account','account-a',NULL,
	    now(),now()+interval '1 month',420,1,25,false,ARRAY['wot:personal'],1)`)
	check(`tier='pioneer_plus' AND source='turnkey_account' AND active_listing_cap=420
	    AND open_market_cap=1 AND merchants_per_market_cap=25 AND NOT commercial_hosting_allowed
	    AND entitled_capabilities=ARRAY['wot:personal'] AND placement_boost=1
	    AND external_subscription_id='account-a' AND payment_hash IS NULL
	    AND expires_at=starts_at+interval '1 month'`)

	exec(`SELECT private.replace_grant($1,'renaissance','turnkey_account','account-a',NULL,
    now(),now()+interval '1 year',690,2,100,true,ARRAY['wot:personal'],1)`)
	check("open_market_cap=2 AND merchants_per_market_cap=100 AND commercial_hosting_allowed")
	e := NewEngine(nil)
	for _, source := range []string{"l402", "contextvm_cep8"} {
		if _, err := e.GrantSubscriptionEntitlement(ctx, pool, pk, "artisan", source, ""); err != nil {
			t.Fatal(err)
		}
		check(`tier='artisan' AND active_listing_cap=210 AND open_market_cap=1 AND merchants_per_market_cap=25
        AND NOT commercial_hosting_allowed AND external_subscription_id IS NULL AND placement_boost=1.15
        AND expires_at-starts_at=interval '30 days' AND entitled_capabilities=ARRAY['wot:personal']`)
		exec(`SELECT private.replace_grant($1,'explorer','turnkey_account','account-b',NULL,
       now(),now()+interval '1 day',42,0,0,false,ARRAY['wot:personal'],1)`)
		check(`tier='explorer' AND active_listing_cap=42 AND open_market_cap=0 AND merchants_per_market_cap=0
        AND NOT commercial_hosting_allowed AND external_subscription_id='account-b' AND placement_boost=1
        AND payment_hash IS NULL AND expires_at-starts_at=interval '1 day'`)
	}
	exec("UPDATE public.subscriber_entitlements SET expires_at=now() WHERE pubkey=$1")
	var cap int
	if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT active_listing_cap FROM private.active_grants WHERE pubkey=$1),21)`, pk).Scan(&cap); err != nil || cap != 21 {
		t.Fatalf("expected baseline, got %d: %v", cap, err)
	}
}
