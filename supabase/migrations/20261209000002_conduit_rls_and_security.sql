-- ============================================================================
-- Migration 002: Row-Level Security (RLS) & Least-Privilege Hardening
-- Follows Supabase Security Checklist:
--   1. RLS enabled on EVERY table in exposed `public` schema.
--   2. `private` schema locked down; zero SECURITY DEFINER functions in `public`.
--   3. Gift-wrapped private messages (kind: 1059), payment macaroons/challenges,
--      ContextVM sessions, and sync state are completely inaccessible to `anon`
--      and `authenticated` PostgREST clients.
--   4. Public catalog tables expose read-only (`SELECT`) rows where policy_status = 'allowed',
--      while all mutations flow strictly through the Go Khatru Relay / REST backend.
-- ============================================================================

-- Lock down internal `private` schema
REVOKE ALL ON SCHEMA private FROM PUBLIC;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON SCHEMA private FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON SCHEMA private FROM authenticated;
    END IF;
END $$;

-- Enable RLS across every table in `public`
ALTER TABLE public.nostr_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.event_deletions ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.wot_assertions_cache ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.shipping_options ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.marketplace_listings ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.calendar_occurrences ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.event_markets ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.merchant_booths ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.booth_offers ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.brainstorm_search_cache ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.category_feeds ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.entity_tags ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.user_follows ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.social_signals ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.relay_sync_state ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.payment_challenges ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.contextvm_sessions ENABLE ROW LEVEL SECURITY;

-- ============================================================================
-- Dedicated Least-Privilege Backend Role for the Go Khatru Relay
-- ============================================================================
-- In production, connect your Go relay using a dedicated `conduit_relay_app`
-- login role inheriting `conduit_relay_service` (or Supabase `service_role` on
-- server-only connections; NEVER expose `service_role` to browsers).
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'conduit_relay_service') THEN
        CREATE ROLE conduit_relay_service NOLOGIN BYPASSRLS;
    END IF;
END $$;

GRANT USAGE ON SCHEMA public, extensions TO conduit_relay_service;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO conduit_relay_service;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO conduit_relay_service;

-- ============================================================================
-- PostgREST (`anon` / `authenticated`) Read-Only Policies on Public Catalog Data
-- ============================================================================
-- Even though frontends should consume Conduit's `/api/v1/*` and `wss://` endpoints,
-- enabling strict SELECT-only policies protects against accidental Data API exposure:
--   * Private NIP-59 gift wraps (kind 1059 / 13 / 14 / 16 / 17) are NEVER readable via Data API.
--   * Blocked/out-of-policy merchants and products are NEVER readable via Data API.
--   * Payment challenges, macaroons, preimages, search cache internals, and sync watermarks
--     have NO anon/authenticated policies (default-deny).

CREATE POLICY nostr_events_public_read ON public.nostr_events
    FOR SELECT
    TO anon, authenticated
    USING (
        kind IN (0, 3, 5, 7, 1111, 1985, 9735, 10002, 10050, 10063, 11316, 11317, 30382, 30402, 30405, 30406, 30409, 30410, 31922, 31923, 31924, 31925)
    );

CREATE POLICY event_deletions_public_read ON public.event_deletions
    FOR SELECT
    TO anon, authenticated
    USING (true);

CREATE POLICY profiles_public_read ON public.profiles
    FOR SELECT
    TO anon, authenticated
    USING (policy_status = 'allowed');

CREATE POLICY wot_assertions_public_read ON public.wot_assertions_cache
    FOR SELECT
    TO anon, authenticated
    USING (true);

CREATE POLICY shipping_options_public_read ON public.shipping_options
    FOR SELECT
    TO anon, authenticated
    USING (true);

CREATE POLICY marketplace_listings_public_read ON public.marketplace_listings
    FOR SELECT
    TO anon, authenticated
    USING (status = 'active' AND visibility <> 'hidden' AND policy_status = 'allowed');

CREATE POLICY calendar_occurrences_public_read ON public.calendar_occurrences
    FOR SELECT
    TO anon, authenticated
    USING (status = 'active');

CREATE POLICY event_markets_public_read ON public.event_markets
    FOR SELECT
    TO anon, authenticated
    USING (policy_status = 'allowed');

CREATE POLICY merchant_booths_public_read ON public.merchant_booths
    FOR SELECT
    TO anon, authenticated
    USING (status = 'accepted' AND terms_valid = TRUE);

CREATE POLICY booth_offers_public_read ON public.booth_offers
    FOR SELECT
    TO anon, authenticated
    USING (true);

CREATE POLICY category_feeds_public_read ON public.category_feeds
    FOR SELECT
    TO anon, authenticated
    USING (is_active = TRUE);

CREATE POLICY entity_tags_public_read ON public.entity_tags
    FOR SELECT
    TO anon, authenticated
    USING (true);

CREATE POLICY social_signals_public_read ON public.social_signals
    FOR SELECT
    TO anon, authenticated
    USING (true);

-- Explicit revoke of INSERT/UPDATE/DELETE from anon & authenticated across public schema
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON ALL TABLES IN SCHEMA public FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON ALL TABLES IN SCHEMA public FROM authenticated;
    END IF;
END $$;
