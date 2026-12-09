-- ============================================================================
-- Migration 004: Inherited RLS Policies for conduit_relay_service
-- PostgreSQL does NOT inherit the BYPASSRLS attribute across role membership
-- (`GRANT conduit_relay_service TO conduit_relay_app`). Creating explicit
-- permissive policies scoped to `TO service_role, conduit_relay_service`
-- allows least-privilege login roles (`conduit_relay_app`) to read/write via
-- standard INHERIT without needing superuser or BYPASSRLS, while keeping role
-- sets disjoint from `anon, authenticated` (avoiding 0006_multiple_permissive_policies).
-- ============================================================================

GRANT USAGE ON SCHEMA private TO conduit_relay_service;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA private TO conduit_relay_service;

DROP POLICY IF EXISTS brainstorm_search_cache_service_only ON public.brainstorm_search_cache;
DROP POLICY IF EXISTS contextvm_sessions_service_only ON public.contextvm_sessions;
DROP POLICY IF EXISTS payment_challenges_service_only ON public.payment_challenges;
DROP POLICY IF EXISTS relay_sync_state_service_only ON public.relay_sync_state;
DROP POLICY IF EXISTS user_follows_service_only ON public.user_follows;

DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'nostr_events', 'event_deletions', 'profiles', 'wot_assertions_cache',
        'shipping_options', 'marketplace_listings', 'calendar_occurrences',
        'event_markets', 'merchant_booths', 'booth_offers',
        'brainstorm_search_cache', 'category_feeds', 'entity_tags',
        'user_follows', 'social_signals', 'relay_sync_state',
        'payment_challenges', 'contextvm_sessions'
    ]
    LOOP
        pol := tbl || '_relay_service_all';
        EXECUTE format('DROP POLICY IF EXISTS %I ON public.%I', pol, tbl);
        EXECUTE format(
            'CREATE POLICY %I ON public.%I FOR ALL TO service_role, conduit_relay_service USING (true) WITH CHECK (true)',
            pol, tbl
        );
    END LOOP;
END $$;
