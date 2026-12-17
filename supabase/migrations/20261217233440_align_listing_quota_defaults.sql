-- Preserve issued grants and operator-defined rules. Only update the stock
-- template where each cap still matches its previous default.
ALTER TABLE public.profiles ALTER COLUMN active_listing_cap SET DEFAULT 21;
ALTER TABLE public.subscriber_entitlements ALTER COLUMN active_listing_cap SET DEFAULT 210;

UPDATE public.profiles SET active_listing_cap = DEFAULT
WHERE subscription_tier = 'free' AND active_listing_cap = 25;

UPDATE public.monetization_rulesets
SET rules_json = jsonb_set(rules_json, '{tiers,free,active_listing_cap}', '21', false)
WHERE id = 'ace-default-v1' AND version = 1
  AND rules_json #> '{tiers,free,active_listing_cap}' = '25'::jsonb;

UPDATE public.monetization_rulesets
SET rules_json = jsonb_set(rules_json, '{tiers,pro,active_listing_cap}', '210', false)
WHERE id = 'ace-default-v1' AND version = 1
  AND rules_json #> '{tiers,pro,active_listing_cap}' = '250'::jsonb;

UPDATE public.monetization_rulesets
SET rules_json = jsonb_set(rules_json, '{tiers,enterprise,active_listing_cap}', '2100', false)
WHERE id = 'ace-default-v1' AND version = 1
  AND rules_json #> '{tiers,enterprise,active_listing_cap}' = '5000'::jsonb;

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
        SET subscription_tier = 'free',
            active_listing_cap = DEFAULT,
            subscription_expires_at = NULL
        WHERE pubkey = target_pk;
    END IF;

    RETURN COALESCE(NEW, OLD);
END;
$$;
