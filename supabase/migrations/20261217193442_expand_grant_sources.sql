-- Each row remains a grant to one pubkey. Several grants can share a billing reference.
ALTER TABLE public.subscriber_entitlements
    DROP CONSTRAINT subscriber_entitlements_source_check,
    ADD CONSTRAINT subscriber_entitlements_source_check CHECK (
        source IN ('l402', 'contextvm_cep8', 'admin_grant', 'promo',
                   'turnkey_account', 'partner', 'internal', 'trial')
    ),
    ADD COLUMN external_subscription_id text CHECK (
        external_subscription_id IS NULL OR
        (char_length(external_subscription_id) <= 255 AND external_subscription_id ~ '[^[:space:]]')
    );

COMMENT ON COLUMN public.subscriber_entitlements.external_subscription_id IS
    'Opaque upstream subscription reference scoped by source. Shared by independent per-key grants.';

CREATE INDEX idx_subscriber_entitlements_external_subscription
    ON public.subscriber_entitlements (source, external_subscription_id, pubkey)
    WHERE external_subscription_id IS NOT NULL;

-- A pubkey has a single current state. Do not choose a winner among duplicates.
DROP TRIGGER trg_sync_profile_entitlement ON public.subscriber_entitlements;
DROP FUNCTION private.sync_profile_from_entitlement();
ALTER TABLE public.profiles
    DROP COLUMN subscription_tier,
    DROP COLUMN subscription_expires_at,
    DROP COLUMN active_listing_cap;
DROP INDEX public.idx_subscriber_entitlements_pubkey_active;
ALTER TABLE public.subscriber_entitlements
    ADD UNIQUE (pubkey),
    ALTER COLUMN active_listing_cap DROP DEFAULT,
    ADD COLUMN open_market_cap integer NOT NULL DEFAULT 0 CHECK (open_market_cap >= 0),
    ADD COLUMN merchants_per_market_cap integer NOT NULL DEFAULT 0 CHECK (merchants_per_market_cap >= 0),
    ADD COLUMN commercial_hosting_allowed boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN public.subscriber_entitlements.tier IS
    'Plan label for administration only. No permissions are derived from this value.';

-- One validity check for every user permission. No grant means baseline access.
CREATE VIEW private.active_grants WITH (security_invoker = true) AS
SELECT g.* FROM public.subscriber_entitlements g
JOIN public.profiles p USING (pubkey)
WHERE p.policy_status = 'allowed' AND g.status = 'active'
  AND g.starts_at <= statement_timestamp() AND g.expires_at > statement_timestamp();

-- Trusted issuers supply the entire replacement. No term arithmetic or catalog lookup.
CREATE FUNCTION private.replace_grant(
    subject text, plan text, origin text, external_ref text, payment text,
    valid_from timestamptz, valid_until timestamptz, listings integer,
    markets integer, merchants integer, fees boolean, capabilities text[], boost numeric
) RETURNS void LANGUAGE sql SECURITY INVOKER SET search_path = '' AS $$
    INSERT INTO public.profiles(pubkey) VALUES (subject) ON CONFLICT DO NOTHING;
    INSERT INTO public.subscriber_entitlements
        (pubkey, tier, source, external_subscription_id, payment_hash, starts_at, expires_at,
         active_listing_cap, open_market_cap, merchants_per_market_cap, commercial_hosting_allowed,
         entitled_capabilities, placement_boost)
    VALUES (subject, plan, origin, external_ref, payment, valid_from, valid_until,
            listings, markets, merchants, fees, capabilities, boost)
    ON CONFLICT (pubkey) DO UPDATE SET
        tier = excluded.tier, source = excluded.source, status = 'active', notes = NULL,
        external_subscription_id = excluded.external_subscription_id, payment_hash = excluded.payment_hash,
        starts_at = excluded.starts_at, expires_at = excluded.expires_at,
        active_listing_cap = excluded.active_listing_cap, open_market_cap = excluded.open_market_cap,
        merchants_per_market_cap = excluded.merchants_per_market_cap,
        commercial_hosting_allowed = excluded.commercial_hosting_allowed,
        entitled_capabilities = excluded.entitled_capabilities, placement_boost = excluded.placement_boost;
$$;
REVOKE ALL ON FUNCTION private.replace_grant FROM PUBLIC, anon, authenticated;
REVOKE ALL ON private.active_grants FROM PUBLIC, anon, authenticated;
GRANT USAGE ON SCHEMA private TO service_role, conduit_relay_service;
GRANT EXECUTE ON FUNCTION private.replace_grant TO service_role, conduit_relay_service;
GRANT SELECT ON private.active_grants TO service_role, conduit_relay_service;
