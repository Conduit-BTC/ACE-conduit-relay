-- ============================================================================
-- Migration 006: Handle DELETE in subscriber_entitlements Profile Sync Trigger
-- Ensures deleting an entitlement row in Supabase Studio (in addition to INSERT
-- or UPDATE) automatically recalculates `public.profiles` subscription state.
-- ============================================================================

CREATE OR REPLACE FUNCTION private.sync_profile_from_entitlement()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = ''
AS $$
DECLARE
    target_pk TEXT;
    best_tier TEXT;
    best_cap  INTEGER;
    best_exp  TIMESTAMPTZ;
BEGIN
    target_pk := COALESCE(NEW.pubkey, OLD.pubkey);
    IF target_pk IS NULL THEN
        RETURN COALESCE(NEW, OLD);
    END IF;

    SELECT se.tier, se.active_listing_cap, se.expires_at
    INTO best_tier, best_cap, best_exp
    FROM public.subscriber_entitlements se
    WHERE se.pubkey = target_pk
      AND se.status = 'active'
      AND se.starts_at <= pg_catalog.now()
      AND se.expires_at > pg_catalog.now()
    ORDER BY se.active_listing_cap DESC, se.expires_at DESC
    LIMIT 1;

    IF best_tier IS NOT NULL THEN
        UPDATE public.profiles
        SET subscription_tier = best_tier,
            active_listing_cap = best_cap,
            subscription_expires_at = best_exp
        WHERE pubkey = target_pk;
    ELSE
        UPDATE public.profiles
        SET subscription_tier = 'free',
            active_listing_cap = 10,
            subscription_expires_at = NULL
        WHERE pubkey = target_pk;
    END IF;

    RETURN COALESCE(NEW, OLD);
END;
$$;

DROP TRIGGER IF EXISTS trg_sync_profile_entitlement ON public.subscriber_entitlements;
CREATE TRIGGER trg_sync_profile_entitlement
    AFTER INSERT OR UPDATE OR DELETE ON public.subscriber_entitlements
    FOR EACH ROW EXECUTE FUNCTION private.sync_profile_from_entitlement();
