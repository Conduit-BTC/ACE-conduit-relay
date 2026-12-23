package reconcile

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Point ACE_TEST_DATABASE_URL at a disposable PostgreSQL with ACE migrations.
func TestVerifiedEventCatalogRules(t *testing.T) {
	url := os.Getenv("ACE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set ACE_TEST_DATABASE_URL for PostgreSQL event catalog test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	orgSK, merchSK := nostr.Generate(), nostr.Generate()
	org, merch := nostr.GetPublicKey(orgSK).Hex(), nostr.GetPublicKey(merchSK).Hex()
	defer func() {
		_, _ = db.Exec(ctx, `DELETE FROM public.profiles WHERE pubkey = ANY($1)`, []string{org, merch})
	}()
	product := "30402:" + merch + ":mug"
	for _, pk := range []string{org, merch} {
		if _, err := db.Exec(ctx, `INSERT INTO public.profiles (pubkey) VALUES ($1)`, pk); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO public.marketplace_listings (coordinate, event_id, pubkey, d_tag, title, price_amount, price_currency, price_frequency, event_created_at, raw_event)
		VALUES ($1, $2, $3, 'mug', 'Mug', 30, 'USD', 'month', 1, '{}')`, product, merch, merch); err != nil {
		t.Fatal(err)
	}

	r := NewReconciler(&config.Config{}, db)
	ts := nostr.Now()
	publish := func(sk nostr.SecretKey, kind nostr.Kind, tags nostr.Tags) {
		t.Helper()
		ts++
		ev := nostr.Event{Kind: kind, CreatedAt: ts, Tags: tags}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		reconcile := map[nostr.Kind]func(context.Context, nostr.Event) error{
			domain.KindCalendarDate: r.ReconcileCalendarOccurrence, domain.KindCalendarTime: r.ReconcileCalendarOccurrence,
			domain.KindCalendarSeries: r.ReconcileCalendarOccurrence, domain.KindEventMarket: r.ReconcileEventMarket,
			domain.KindMerchantBooth: r.ReconcileMerchantBooth,
		}[kind]
		if err := reconcile(ctx, ev); err != nil {
			t.Fatalf("kind %d: %v", kind, err)
		}
	}

	type scenario struct {
		occurrence, calendar nostr.Tags // calendar non-nil schedules the market through a kind:31924 series
		collection           nostr.Tag
		roster               nostr.Tag
		boothExtra           nostr.Tags
		hash                 string
		item                 nostr.Tag
	}
	now := time.Now()
	start, end := now.Unix()-300, now.Unix()+3600
	venue := "https://live.example/watch?v=1&ep=12"
	timed := nostr.Tags{{"start", fmt.Sprint(start)}, {"end", fmt.Sprint(end)}, {"location", venue}}
	today, tomorrow := now.UTC().Format(time.DateOnly), now.UTC().AddDate(0, 0, 1).Format(time.DateOnly)
	lastWeek := now.UTC().AddDate(0, 0, -7).Format(time.DateOnly)
	fee := nostr.Tag{"collection", "custodial", "optional", "500", "5% of subtotal"}
	required := nostr.Tag{"collection", "custodial", "required", "500", "5% of subtotal"}
	timedHash := func(mode, policy string, bps int) string {
		return domain.ComputeEventTermsHash(start, end, venue, mode, policy, bps)
	}

	run := func(name string, s scenario) (occ string, count int, handoff, frequency *string) {
		t.Helper()
		kind := domain.KindCalendarTime
		if len(s.occurrence[0][1]) == len(time.DateOnly) && s.occurrence[0][1][4] == '-' {
			kind = domain.KindCalendarDate
		}
		occ = fmt.Sprintf("%d:%s:%s", kind, org, name)
		mkt := "30409:" + org + ":" + name
		publish(orgSK, kind, append(nostr.Tags{{"d", name}, {"title", name}}, s.occurrence...))
		schedule := occ
		if s.calendar != nil {
			schedule = "31924:" + org + ":" + name
			publish(orgSK, domain.KindCalendarSeries, append(nostr.Tags{{"d", name}, {"title", name}}, s.calendar...))
		}
		roster := s.roster
		if roster == nil {
			roster = nostr.Tag{"merchant", merch}
		}
		market := nostr.Tags{{"d", name}, {"title", name}, {"status", "open"}, {"schedule", schedule}, {"a", schedule}, roster}
		if s.collection != nil {
			market = append(market, s.collection)
		}
		publish(orgSK, domain.KindEventMarket, market)
		item := s.item
		if item == nil {
			item = nostr.Tag{"item", product, "5", "24.00", "USD"}
		}
		publish(merchSK, domain.KindMerchantBooth, append(nostr.Tags{
			{"d", domain.MerchantBoothDTag(mkt, occ)}, {"market", mkt}, {"a", mkt}, {"occurrence", occ}, {"a", occ},
			{"terms_hash", s.hash}, {"status", "accepted"}, item,
		}, s.boothExtra...))
		if err := db.QueryRow(ctx, `SELECT COUNT(*), MAX(handoff_mode), MAX(effective_price_frequency) FROM public.v_verified_event_catalog WHERE market_coordinate = $1`, mkt).
			Scan(&count, &handoff, &frequency); err != nil {
			t.Fatal(err)
		}
		return occ, count, handoff, frequency
	}

	direct := timedHash("direct", "optional", 0)
	member := func(name string) nostr.Tags { return nostr.Tags{{"a", "31923:" + org + ":" + name}} }
	for name, tc := range map[string]struct {
		scenario
		want int
	}{
		"direct":                  {scenario{occurrence: timed, hash: direct}, 1},
		"calendar-member":         {scenario{occurrence: timed, calendar: member("calendar-member"), hash: direct}, 1},
		"calendar-nonmember":      {scenario{occurrence: timed, calendar: member("other"), hash: direct}, 0},
		"stale-terms":             {scenario{occurrence: timed, hash: timedHash("direct", "optional", 1)}, 0},
		"optional-fee-declined":   {scenario{occurrence: timed, collection: fee, hash: timedHash("custodial", "optional", 500)}, 1},
		"optional-fee-accepted":   {scenario{occurrence: timed, collection: fee, boothExtra: nostr.Tags{fee}, hash: timedHash("custodial", "optional", 500)}, 1},
		"required-fee-declined":   {scenario{occurrence: timed, collection: required, hash: timedHash("custodial", "required", 500)}, 0},
		"required-fee-accepted":   {scenario{occurrence: timed, collection: required, boothExtra: nostr.Tags{required}, hash: timedHash("custodial", "required", 500)}, 1},
		"fee-wording-differs":     {scenario{occurrence: timed, collection: fee, boothExtra: nostr.Tags{{"collection", "custodial", "optional", "500", "other"}}, hash: timedHash("custodial", "optional", 500)}, 0},
		"all-day":                 {scenario{occurrence: nostr.Tags{{"start", today}}, hash: domain.ComputeAllDayEventTermsHash(today, "", "", "", "", 0)}, 1},
		"all-day-rescheduled":     {scenario{occurrence: nostr.Tags{{"start", tomorrow}}, hash: domain.ComputeAllDayEventTermsHash(today, "", "", "", "", 0)}, 0},
		"all-day-ended":           {scenario{occurrence: nostr.Tags{{"start", lastWeek}}, hash: domain.ComputeAllDayEventTermsHash(lastWeek, "", "", "", "", 0)}, 0},
		"timed-ended":             {scenario{occurrence: nostr.Tags{{"start", "1000"}, {"end", "2000"}}, hash: domain.ComputeEventTermsHash(1000, 2000, "", "", "", 0)}, 0},
		"more-than-one-location":  {scenario{occurrence: append(timed[:len(timed):len(timed)], nostr.Tag{"location", venue}), hash: direct}, 0},
		"cancelled-occurrence":    {scenario{occurrence: append(timed[:len(timed):len(timed)], nostr.Tag{"status", "cancelled"}), hash: direct}, 0},
		"merchant-not-on-roster":  {scenario{occurrence: timed, roster: nostr.Tag{"merchant", org}, hash: direct}, 0},
		"incomplete-price-hidden": {scenario{occurrence: timed, hash: direct, item: nostr.Tag{"item", product, "5", "24.00"}}, 0},
	} {
		if _, got, _, _ := run(name, tc.scenario); got != tc.want {
			t.Errorf("%s: got %d offers, want %d", name, got, tc.want)
		}
	}

	roster := nostr.Tag{"merchant", merch, "merchant_present", "Booth B2"}
	_, _, handoff, _ := run("pickup", scenario{occurrence: timed, roster: roster, boothExtra: nostr.Tags{{"handoff", "merchant_present", "Booth B2"}}, hash: direct})
	if handoff == nil || *handoff != "merchant_present" {
		t.Errorf("expected matching handoff to be advertised, got %v", handoff)
	}
	_, count, handoff, _ := run("pickup-moved", scenario{occurrence: timed, roster: roster, boothExtra: nostr.Tags{{"handoff", "merchant_present", "Booth A1"}}, hash: direct})
	if count != 1 || handoff != nil {
		t.Errorf("expected stale handoff to drop pickup only, got count=%d handoff=%v", count, handoff)
	}
	if _, _, _, freq := run("one-time", scenario{occurrence: timed, hash: direct}); freq != nil {
		t.Errorf("expected an event price without frequency to be one-time, got %q", *freq)
	}
	if _, _, _, freq := run("inherited", scenario{occurrence: timed, hash: direct, item: nostr.Tag{"item", product, "5"}}); freq == nil || *freq != "month" {
		t.Errorf("expected an inherited price to keep the listing frequency, got %v", freq)
	}
}
