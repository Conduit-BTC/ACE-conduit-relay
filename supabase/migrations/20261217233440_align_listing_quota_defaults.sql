-- These defaults apply to new profiles and to the end of a paid grant.
ALTER TABLE public.profiles
    ALTER COLUMN subscription_tier SET DEFAULT 'journeyman',
    ALTER COLUMN active_listing_cap SET DEFAULT 21;
ALTER TABLE public.subscriber_entitlements ALTER COLUMN active_listing_cap SET DEFAULT 210;

-- Normalize the implicit baseline created by earlier schema migrations.
UPDATE public.profiles
SET subscription_tier = DEFAULT, active_listing_cap = DEFAULT
WHERE subscription_tier = 'free';

-- Use the column default for subsequent downgrades.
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
        SET subscription_tier = 'journeyman',
            active_listing_cap = DEFAULT,
            subscription_expires_at = NULL
        WHERE pubkey = target_pk;
    END IF;

    RETURN COALESCE(NEW, OLD);
END;
$$;
