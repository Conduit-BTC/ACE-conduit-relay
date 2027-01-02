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
func TestConcurrentMarketAdmission(t *testing.T) {
	url := os.Getenv("ACE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set ACE_TEST_DATABASE_URL for PostgreSQL quota test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk).Hex()
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, pk); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO public.profiles(pubkey) VALUES ($1)`)
	defer exec(`DELETE FROM public.profiles WHERE pubkey=$1`)
	defer exec(`DELETE FROM public.nostr_events WHERE pubkey=$1`)
	exec(`INSERT INTO public.subscriber_entitlements(pubkey,tier,active_listing_cap,open_market_cap,merchants_per_market_cap,expires_at) VALUES ($1,'example',210,1,25,now()+interval '1 day')`)
	r := NewReconciler(&config.Config{}, db)
	ts := nostr.Now()
	market := func(d, status string, extra ...nostr.Tag) nostr.Event {
		ts++
		tags := nostr.Tags{{"d", d}, {"title", "Market"}, {"schedule", "31924:" + pk + ":weekly"}, {"status", status}}
		ev := nostr.Event{Kind: domain.KindEventMarket, CreatedAt: ts, Tags: append(tags, extra...)}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	const remote = "wss://other.example"
	a, b := market("a", "open"), market("b", "open")
	result := make(chan error, 1)
	go func() { result <- SaveRawAndReconcile(ctx, db, r, a, "conduit") }()
	errB := SaveRawAndReconcile(ctx, db, r, b, remote)
	errA := <-result
	winner, loser := "a", "b"
	if errB == nil {
		winner, loser = loser, winner
		errA, errB = errB, errA
	}
	if errA != nil || !IsPermanentRejection(errB) {
		t.Fatalf("expected one accepted market: %v, %v", errA, errB)
	}

	write := func(ev nostr.Event, ok bool) {
		t.Helper()
		err := SaveRawAndReconcile(ctx, db, r, ev, remote)
		if (ok && err != nil) || (!ok && !IsPermanentRejection(err)) {
			t.Fatalf("want acceptance %v, got %v", ok, err)
		}
	}
	roster := make(nostr.Tags, 25)
	for i := range roster {
		roster[i] = nostr.Tag{"merchant", fmt.Sprintf("%064x", i+1)}
	}
	write(market(winner, "open", append(roster, roster[0])...), true)
	write(market(winner, "open", append(roster, nostr.Tag{"merchant", fmt.Sprintf("%064x", 26)})...), false)
	fee := nostr.Tag{"collection", "split", "optional", "500", "5%"}
	write(market(winner, "open", fee), false)
	write(market(winner, "open", nostr.Tag{"collection", "required", "1", "legacy"}), false)
	write(market(winner, "open", fee, nostr.Tag{"collection", "direct", "optional", "0", ""}), false)
	var raw, open int
	if err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM public.nostr_events WHERE pubkey=$1),
 (SELECT count(*) FROM public.event_markets WHERE organizer_pubkey=$1 AND status='open' AND collection_rate_bps=0 AND cardinality(admitted_pubkeys)=25)`, pk).Scan(&raw, &open); err != nil || raw != 1 || open != 1 {
		t.Fatalf("raw=%d open=%d err=%v", raw, open, err)
	}
	write(market(winner, "closed"), true)
	write(market(loser, "open"), true)
	write(market(winner, "open"), false)
	exec(`UPDATE public.subscriber_entitlements SET tier='patron',source='turnkey_account' WHERE pubkey=$1`)
	write(market(winner, "open"), false)
	write(market(loser, "open", fee), false)
	exec(`UPDATE public.subscriber_entitlements SET tier='renaissance', open_market_cap=2,
    merchants_per_market_cap=100,commercial_hosting_allowed=true WHERE pubkey=$1`)
	for i := 26; i <= 100; i++ {
		roster = append(roster, nostr.Tag{"merchant", fmt.Sprintf("%064x", i)})
	}
	write(market(winner, "open", append(roster, fee)...), true)
	write(market(winner, "open", append(roster, nostr.Tag{"merchant", fmt.Sprintf("%064x", 101)})...), false)
	write(market("third", "open"), false)
	exec(`UPDATE public.subscriber_entitlements SET open_market_cap=3, merchants_per_market_cap=250 WHERE pubkey=$1`)
	for i := 101; i <= 250; i++ {
		roster = append(roster, nostr.Tag{"merchant", fmt.Sprintf("%064x", i)})
	}
	write(market("third", "open", append(roster, fee)...), true)
	write(market("third", "open", append(roster, nostr.Tag{"merchant", fmt.Sprintf("%064x", 251)})...), false)
	write(market("fourth", "open"), false)
	write(market("third", "closed", fee), true)
	exec(`UPDATE public.subscriber_entitlements SET commercial_hosting_allowed=false WHERE pubkey=$1`)
	write(market(winner, "closed", fee), false)
	write(market(winner, "closed"), true)
	write(market(loser, "open"), true)
	exec(`UPDATE public.subscriber_entitlements SET status='revoked' WHERE pubkey=$1`)
	write(market(loser, "open"), false)
}
