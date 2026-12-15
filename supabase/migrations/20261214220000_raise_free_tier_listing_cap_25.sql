-- ============================================================================
-- Migration 007: Raise Free-Tier Active Listing Cap Default to 25
-- Aligns `public.profiles.active_listing_cap` default, existing free-tier rows,
-- and the `private.sync_profile_from_entitlement()` downgrade fallback with the
-- 25-listing free tier allowance.
-- ============================================================================

ALTER TABLE public.profiles
    ALTER COLUMN active_listing_cap SET DEFAULT 25;

UPDATE public.profiles
SET active_listing_cap = 25
WHERE subscription_tier = 'free'
  AND active_listing_cap < 25;

UPDATE public.monetization_rulesets
SET rules_json = jsonb_set(rules_json, '{tiers,free,active_listing_cap}', '25'::jsonb, FALSE),
    updated_at = NOW()
WHERE id = 'ace-default-v1'
  AND version = 1
  AND rules_json #>> '{tiers,free,active_listing_cap}' = '10';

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
            active_listing_cap = 25,
            subscription_expires_at = NULL
        WHERE pubkey = target_pk;
    END IF;

    RETURN COALESCE(NEW, OLD);
END;
$$;
