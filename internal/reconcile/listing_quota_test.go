package reconcile

import (
	"errors"
	"os"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

func TestListingQuotaPostgres(t *testing.T) {
	if os.Getenv("CONDUIT_LIVE_SUPABASE_TEST") != "1" {
		t.Skip("requires isolated PostgreSQL with ACE migrations")
	}
	ctx := t.Context()
	cfg := config.Load()
	cfg.JourneymanTierListingCap = 21
	pool, err := db.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	r := &Reconciler{cfg: cfg, db: pool}
	for tier, limit := range map[string]int{"journeyman": 21, "craftsman": 69, "artisan": 210, "guildmaster": 690, "patron": 1200, "explorer_store": 42, "pioneer_plus": 420} {
		t.Run(tier, func(t *testing.T) {
			sk := nostr.Generate()
			pk := sk.Public().Hex()
			now := nostr.Now()
			listing := func(d, status string, offset nostr.Timestamp) nostr.Event {
				tags := nostr.Tags{{"d", d}, {"title", "Shirt"}, {"price", "1", "SAT"}, {"status", status}}
				if d == "shirt" {
					tags = append(tags, nostr.Tag{"type", "variable", "digital"})
				} else {
					tags = append(tags, nostr.Tag{"type", "variation", "digital"}, nostr.Tag{"a", "30402:" + pk + ":shirt"})
				}
				ev := nostr.Event{Kind: domain.KindProductListing, CreatedAt: now + offset, Tags: tags}
				if err := ev.Sign(sk); err != nil {
					t.Fatal(err)
				}
				return ev
			}
			defer pool.Exec(ctx, "DELETE FROM public.profiles WHERE pubkey=$1", pk)
			defer pool.Exec(ctx, "DELETE FROM public.nostr_events WHERE pubkey=$1", pk)
			defer pool.Exec(ctx, "DELETE FROM public.event_deletions WHERE pubkey=$1", pk)
			wotScore := 0.0
			if tier == "journeyman" {
				wotScore = cfg.MinPublishWoT
			}
			_, err := pool.Exec(ctx, "INSERT INTO public.profiles(pubkey,wot_score) VALUES ($1,$2)", pk, wotScore)
			if err == nil && tier != "journeyman" {
				_, err = pool.Exec(ctx, `INSERT INTO public.subscriber_entitlements(pubkey,tier,active_listing_cap,expires_at)
                    VALUES ($1,$2,$3,now()+interval '1 day')`, pk, tier, limit)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = pool.Exec(ctx, `INSERT INTO public.marketplace_listings(coordinate,pubkey,event_id,d_tag,title,price_amount,event_created_at,raw_event)
				SELECT '30402:'||$1::text||':'||i,$1,repeat(md5($1||i::text),2),i::text,'Seed',1,1,'{}'::jsonb
				FROM generate_series(1,$2::int) i`, pk, limit-2)
			if err != nil {
				t.Fatal(err)
			}
			const remote = "wss://other.example"
			save := func(ev nostr.Event, origin string, want error) {
				t.Helper()
				if err := SaveRawAndReconcile(ctx, pool, r, ev, origin); !errors.Is(err, want) {
					t.Fatalf("save %v via %s: %v, want %v", ev.Tags, origin, err, want)
				}
			}
			save(listing("shirt", "active", 0), remote, nil)
			red := listing("red", "active", 1)
			save(red, "conduit", nil)
			save(red, remote, nil)
			save(listing("red", "active", 2), remote, nil)
			blue := listing("blue", "active", 3)
			save(blue, remote, ErrListingCap)
			save(blue, "conduit", ErrListingCap)
			save(listing("red", "hidden", 3), "conduit", nil)
			save(blue, remote, nil)
			save(listing("red", "active", 4), "conduit", ErrListingCap)
			var hidden bool
			if err := pool.QueryRow(ctx, `SELECT created_at=$2 FROM public.nostr_events WHERE pubkey=$1 AND d_tag='red'`, pk, int64(now+3)).Scan(&hidden); err != nil || !hidden {
				t.Fatalf("rejected reactivation replaced hidden winner: %v", err)
			}

			deletion := nostr.Event{Kind: domain.KindDeletion, CreatedAt: now + 5, Tags: nostr.Tags{{"a", "30402:" + pk + ":blue"}}}
			if err := deletion.Sign(sk); err != nil {
				t.Fatal(err)
			}
			save(deletion, "conduit", nil)
			start := make(chan struct{})
			results := make(chan error, 2)
			for d, origin := range map[string]string{"green": "conduit", "black": remote} {
				ev := listing(d, "active", 6)
				go func() { <-start; results <- SaveRawAndReconcile(ctx, pool, r, ev, origin) }()
			}
			close(start)
			a, b := <-results, <-results
			if !(a == nil && errors.Is(b, ErrListingCap) || b == nil && errors.Is(a, ErrListingCap)) {
				t.Fatalf("last slot: %v / %v", a, b)
			}
			var active, raw int
			err = pool.QueryRow(ctx, `SELECT count(*),(SELECT count(*) FROM public.nostr_events WHERE pubkey=$1 AND d_tag IN ('green','black'))
				FROM public.marketplace_listings WHERE pubkey=$1 AND status='active'`, pk).Scan(&active, &raw)
			if err != nil || active != limit || raw != 1 {
				t.Fatalf("active=%d want %d, competing raw events=%d want 1: %v", active, limit, raw, err)
			}
			if tier != "journeyman" {
				if _, err := pool.Exec(ctx, `UPDATE public.subscriber_entitlements SET expires_at=now() WHERE pubkey=$1`, pk); err != nil {
					t.Fatal(err)
				}
				save(listing("extra", "active", 7), remote, ErrListingCap)
				save(listing("shirt", "active", 8), "conduit", nil)
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.marketplace_listings WHERE pubkey=$1 AND status='active'`, pk).Scan(&active); err != nil || active != limit {
					t.Fatalf("expiry retained %d of %d listings: %v", active, limit, err)
				}
			}
		})
	}

	t.Run("non_wot_unpaid_rejected_until_granted", func(t *testing.T) {
		sk := nostr.Generate()
		pk := sk.Public().Hex()
		defer pool.Exec(ctx, "DELETE FROM public.profiles WHERE pubkey=$1", pk)
		defer pool.Exec(ctx, "DELETE FROM public.nostr_events WHERE pubkey=$1", pk)
		if _, err := pool.Exec(ctx, "INSERT INTO public.profiles(pubkey,wot_score) VALUES ($1,0)", pk); err != nil {
			t.Fatal(err)
		}
		ev := nostr.Event{
			Kind:      domain.KindProductListing,
			CreatedAt: nostr.Now(),
			Tags:      nostr.Tags{{"d", "item-1"}, {"title", "Item"}, {"price", "10", "SAT"}, {"status", "active"}},
		}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		if err := SaveRawAndReconcile(ctx, pool, r, ev, "wss://other.example"); !errors.Is(err, ErrListingCap) {
			t.Fatalf("remote non-WoT unpaid import: got %v, want ErrListingCap", err)
		}
		if err := SaveRawAndReconcile(ctx, pool, r, ev, "conduit"); !errors.Is(err, ErrListingCap) {
			t.Fatalf("local non-WoT unpaid publish: got %v, want ErrListingCap", err)
		}
		// Granting a Managed/paid grant bypasses Conduit WoT even at wot_score = 0.
		if _, err := pool.Exec(ctx, `SELECT private.replace_grant($1,'explorer','turnkey_account','sub_intro',NULL,now(),now()+interval '30 days',42,0,0,false,'{}'::text[],1)`, pk); err != nil {
			t.Fatal(err)
		}
		if err := SaveRawAndReconcile(ctx, pool, r, ev, "wss://other.example"); err != nil {
			t.Fatalf("granted non-WoT import should succeed: %v", err)
		}
	})
}
