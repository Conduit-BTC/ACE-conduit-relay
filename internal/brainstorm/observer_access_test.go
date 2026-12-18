package brainstorm

import (
	"os"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/reconcile"
)

func TestPersonalSearchRequiresVerifiedAccess(t *testing.T) {
	root, key := strings.Repeat("1", 64), strings.Repeat("2", 64)
	s := NewService(&config.Config{ConduitRootObserverPubkey: root}, nil, nil)
	for _, q := range []SearchRequest{{ObserverPubkey: key}, {Query: "tea observer:" + key}, {Query: "observer:me"}} {
		if _, err := s.Search(t.Context(), q); err != ErrObserverAuth {
			t.Fatalf("unauthenticated %+v: %v", q, err)
		}
		if _, err := s.SearchAs(t.Context(), key, q); err != ErrObserverUnavailable {
			t.Fatalf("no grant store %+v: %v", q, err)
		}
	}
	for _, observer := range []string{"", root} {
		if _, err := s.Search(t.Context(), SearchRequest{ObserverPubkey: observer}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPersonalSearchPostgres(t *testing.T) {
	if os.Getenv("CONDUIT_LIVE_SUPABASE_TEST") != "1" {
		t.Skip("requires isolated PostgreSQL with ACE migrations")
	}
	ctx := t.Context()
	cfg := config.Load()
	cfg.BrainstormSearchRelays = nil
	cfg.ConduitRootObserverPubkey = nostr.Generate().Public().Hex()
	pool, err := db.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	svc := NewService(cfg, pool, nil)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	a, b := nostr.Generate(), nostr.Generate()
	me, friend := a.Public().Hex(), b.Public().Hex()
	for _, pk := range []string{me, friend} {
		defer exec("DELETE FROM public.profiles WHERE pubkey=$1", pk)
		defer exec("DELETE FROM public.nostr_events WHERE pubkey=$1", pk)
		exec("INSERT INTO public.profiles (pubkey) VALUES ($1)", pk)
	}
	// Seed the observer cache before granting either key access.
	for _, pk := range []string{me, friend} {
		hash := HashSearchQuery(SearchRequest{Query: "tea", Scope: "all", Limit: 30, ObserverPubkey: pk})
		defer exec("DELETE FROM public.brainstorm_search_cache WHERE query_hash=$1", hash)
		exec(`INSERT INTO public.brainstorm_search_cache
    (query_hash,scope,observer_pubkey,raw_query,source_relay,matched_pubkeys,expires_at,stale_until)
    VALUES ($1,'all',$2,'tea','test',ARRAY[$2::text],now()+interval '1 hour',now()+interval '1 day')`, hash, pk)
	}
	search := func(target, source string, want error) {
		t.Helper()
		res, err := svc.SearchAs(ctx, me, SearchRequest{Query: "tea observer:" + target})
		if err != want || (want == nil && (res == nil || res.Source != source)) || (want != nil && res != nil) {
			t.Fatalf("observer %s: got %+v, %v; want %q, %v", target, res, err, source, want)
		}
	}
	deny := func() { t.Helper(); search(friend, "", ErrObserverDenied) }
	search("me", "", ErrObserverDenied)
	exec(`INSERT INTO public.subscriber_entitlements(pubkey,tier,source,active_listing_cap,expires_at)
    VALUES ($1,'patron','l402',1200,now()+interval '1 day')`, me)
	search("me", "", ErrObserverDenied)
	exec("UPDATE public.subscriber_entitlements SET tier='unrecognized', entitled_capabilities=ARRAY['wot:personal'] WHERE pubkey=$1", me)
	search("me", "cache_fresh", nil)
	deny()
	follow := func(sk nostr.SecretKey, peer string, ts nostr.Timestamp) {
		t.Helper()
		ev := nostr.Event{Kind: 3, CreatedAt: ts}
		if peer != "" {
			ev.Tags = nostr.Tags{{"p", peer}}
		}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		if err := reconcile.SaveRawAndReconcile(ctx, pool, nil, ev, "conduit"); err != nil {
			t.Fatal(err)
		}
	}
	follow(a, friend, 1)
	follow(b, me, 1)
	deny()
	// Model a bundled Explorer grant with basic merchant limits, independently
	// of how the managed account service provisions that row.
	exec(`INSERT INTO public.subscriber_entitlements(pubkey,tier,source,expires_at,active_listing_cap,entitled_capabilities)
    VALUES ($1,'explorer','turnkey_account',now()+interval '1 day',21,ARRAY['wot:personal'])`, friend)
	search(friend, "cache_fresh", nil)
	follow(a, "", 2)
	deny()
	follow(a, friend, 3)
	follow(b, "", 2)
	deny()
	follow(b, me, 3)
	exec("UPDATE public.brainstorm_search_cache SET expires_at=now()-interval '1 hour' WHERE observer_pubkey=$1", friend)
	search(friend, "cache_stale_fallback", nil)
	exec("UPDATE public.subscriber_entitlements SET expires_at=now() WHERE pubkey=$1", friend)
	deny()
	exec("UPDATE public.subscriber_entitlements SET expires_at=now()+interval '1 day',source='promo' WHERE pubkey=$1", friend)
	search(friend, "cache_stale_fallback", nil)
	exec("UPDATE public.subscriber_entitlements SET source='l402' WHERE pubkey=$1", friend)
	search(friend, "cache_stale_fallback", nil)
	exec("UPDATE public.subscriber_entitlements SET status='revoked' WHERE pubkey=$1", me)
	search("me", "", ErrObserverDenied)
	deny()
}
