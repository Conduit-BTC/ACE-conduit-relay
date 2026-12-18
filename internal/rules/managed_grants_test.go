package rules

import (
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
		Role   string
		Count  int
		Tier   string
		Cap    int      `json:"active_listing_cap"`
		Rights []string `json:"entitled_capabilities"`
	}
	var catalog struct {
		Source string
		Offers map[string]struct {
			Grants []grant
			AddOns []struct {
				Role  string
				Max   int `json:"max_quantity"`
				Extra int `json:"additional_active_listings"`
				Cap   int `json:"resulting_active_listing_cap"`
			} `json:"add_ons"`
		}
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatal(err)
	}
	wot := []string{"wot:personal"}
	owner := grant{"owner", 1, "journeyman", 21, wot}
	expected := map[string][]grant{
		"explorer":    {owner, {"store", 1, "craftsman", 42, wot}},
		"pioneer":     {owner, {"store", 1, "artisan", 210, wot}},
		"renaissance": {owner, {"store", 3, "guildmaster", 690, wot}, {"assigned_team_member", 2, "journeyman", 21, wot}},
	}
	if catalog.Source != "turnkey_account" || len(catalog.Offers) != len(expected) {
		t.Fatal("invalid managed catalog")
	}
	for name, want := range expected {
		offer := catalog.Offers[name]
		if !reflect.DeepEqual(offer.Grants, want) {
			t.Errorf("%s: unexpected grants %+v", name, offer.Grants)
		}
		if name == "pioneer" {
			if len(offer.AddOns) != 1 {
				t.Fatal("expected one Pioneer option")
			}
			add := offer.AddOns[0]
			if add.Role != "store" || add.Max != 1 || add.Extra != 210 || add.Cap != 420 {
				t.Fatal("invalid store top-up")
			}
		} else if len(offer.AddOns) != 0 {
			t.Errorf("%s: unexpected add-on", name)
		}
	}
}

// Run on a disposable database with the account-source and catalog migrations.
func TestManagedAndDirectTermsPostgres(t *testing.T) {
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
	exec("INSERT INTO public.profiles(pubkey) VALUES ($1)")
	defer exec("DELETE FROM public.profiles WHERE pubkey=$1")
	// Simulate a Pioneer store with the extra 210 slots. Only the external
	// service supplies this term, reference and cap. No relay invoice exists.
	exec(`INSERT INTO public.subscriber_entitlements
		(pubkey,source,external_subscription_id,tier,active_listing_cap,entitled_capabilities,expires_at)
		VALUES ($1,'turnkey_account','managed-'||$1,'artisan',420,ARRAY['wot:personal'],now()+interval '1 year')`)
	checkCap := func(want int) {
		t.Helper()
		var cap int
		if err := pool.QueryRow(ctx, "SELECT active_listing_cap FROM public.profiles WHERE pubkey=$1", pk).Scan(&cap); err != nil || cap != want {
			t.Fatalf("cap=%d want=%d: %v", cap, want, err)
		}
	}
	checkCap(420)
	e := NewEngine(nil)
	for i, source := range []string{"l402", "contextvm_cep8"} {
		if _, err := e.GrantSubscriptionEntitlement(ctx, pool, pk, "artisan", source, ""); err != nil {
			t.Fatal(err)
		}
		var days int
		if err := pool.QueryRow(ctx, `SELECT round(extract(epoch FROM expires_at-now())/86400)::int
			FROM public.subscriber_entitlements WHERE pubkey=$1 AND source=$2`, pk, source).Scan(&days); err != nil || days != 30*(i+1) {
			t.Fatalf("%s: %d days, %v", source, days, err)
		}
		checkCap(420)
	}
	exec("UPDATE public.subscriber_entitlements SET status='revoked' WHERE pubkey=$1 AND source='turnkey_account' AND payment_hash IS NULL")
	checkCap(210)
}
