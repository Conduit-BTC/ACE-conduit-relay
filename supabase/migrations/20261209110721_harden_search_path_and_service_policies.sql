-- ============================================================================
-- Migration 003: Pin Function search_path & Explicit Service-Only RLS Policies
-- Resolves Supabase Advisor lints:
--   * 0011_function_search_path_mutable on private.touch_updated_at()
--   * 0008_rls_enabled_no_policy on internal service-only tables while keeping
--     anon/authenticated 100% blocked from PostgREST access.
-- ============================================================================

CREATE OR REPLACE FUNCTION private.touch_updated_at()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = ''
AS $$
BEGIN
    NEW.updated_at = pg_catalog.now();
    RETURN NEW;
END;
$$;

CREATE POLICY brainstorm_search_cache_service_only ON public.brainstorm_search_cache
    FOR ALL
    TO service_role
    USING (true)
    WITH CHECK (true);

CREATE POLICY contextvm_sessions_service_only ON public.contextvm_sessions
    FOR ALL
    TO service_role
    USING (true)
    WITH CHECK (true);

CREATE POLICY payment_challenges_service_only ON public.payment_challenges
    FOR ALL
    TO service_role
    USING (true)
    WITH CHECK (true);

CREATE POLICY relay_sync_state_service_only ON public.relay_sync_state
    FOR ALL
    TO service_role
    USING (true)
    WITH CHECK (true);

CREATE POLICY user_follows_service_only ON public.user_follows
    FOR ALL
    TO service_role
    USING (true)
    WITH CHECK (true);
