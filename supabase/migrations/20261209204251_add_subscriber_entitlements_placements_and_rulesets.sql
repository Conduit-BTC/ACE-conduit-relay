-- ============================================================================
-- Migration 005: Paid Subscriber Controls, Configurable Monetization Rulesets,
--                and Product Placement Ledger
-- ============================================================================

-- Allow custom tier names defined in JSON rulesets (beyond 'free'/'pro'/'enterprise')
ALTER TABLE public.profiles DROP CONSTRAINT IF EXISTS profiles_subscription_tier_check;
ALTER TABLE public.profiles ADD CONSTRAINT profiles_subscription_tier_check
    CHECK (char_length(subscription_tier) BETWEEN 1 AND 64);

-- 1. Versioned JSON Monetization & Feed Delivery Rulesets (optional DB override of config/monetization_rules.json)
CREATE TABLE public.monetization_rulesets (
    id              TEXT PRIMARY KEY CHECK (char_length(id) BETWEEN 1 AND 64),
    version         INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1),
    name            TEXT NOT NULL,
    description     TEXT,
    is_active       BOOLEAN NOT NULL DEFAULT FALSE,
    rules_json      JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX idx_monetization_rulesets_single_active
    ON public.monetization_rulesets ((is_active))
    WHERE is_active = TRUE;

CREATE TRIGGER trg_monetization_rulesets_updated_at
    BEFORE UPDATE ON public.monetization_rulesets
    FOR EACH ROW EXECUTE FUNCTION private.touch_updated_at();

-- 2. Paid Subscriber Entitlements & Admin Controls Ledger
-- Synchronizes automatically with `public.profiles` so admins can grant, pause,
-- extend, or revoke subscriber access directly in Supabase Studio or via L402/ContextVM.
CREATE TABLE public.subscriber_entitlements (
    id                      BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    pubkey                  TEXT NOT NULL REFERENCES public.profiles(pubkey) ON DELETE CASCADE,
    tier                    TEXT NOT NULL CHECK (char_length(tier) BETWEEN 1 AND 64),
    status                  TEXT NOT NULL DEFAULT 'active'
                            CHECK (status IN ('active', 'paused', 'revoked', 'expired')),
    active_listing_cap      INTEGER NOT NULL DEFAULT 250 CHECK (active_listing_cap >= 0),
    entitled_capabilities   TEXT[] NOT NULL DEFAULT '{}',
    placement_boost         NUMERIC(5, 2) NOT NULL DEFAULT 1.00
                            CHECK (placement_boost >= 1.00 AND placement_boost <= 10.00),
    payment_hash            TEXT REFERENCES public.payment_challenges(payment_hash) ON DELETE SET NULL,
    source                  TEXT NOT NULL DEFAULT 'l402'
                            CHECK (source IN ('l402', 'contextvm_cep8', 'admin_grant', 'promo')),
    notes                   TEXT,
    starts_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at              TIMESTAMPTZ NOT NULL,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_subscriber_entitlements_pubkey_active
    ON public.subscriber_entitlements (pubkey, expires_at DESC)
    WHERE status = 'active';
CREATE INDEX idx_subscriber_entitlements_payment_hash
    ON public.subscriber_entitlements (payment_hash)
    WHERE payment_hash IS NOT NULL;
CREATE INDEX idx_subscriber_entitlements_capabilities
    ON public.subscriber_entitlements USING GIN (entitled_capabilities);

CREATE TRIGGER trg_subscriber_entitlements_updated_at
    BEFORE UPDATE ON public.subscriber_entitlements
    FOR EACH ROW EXECUTE FUNCTION private.touch_updated_at();

-- Internal trigger keeping `public.profiles` quota & tier aligned when entitlements are granted or revoked
CREATE OR REPLACE FUNCTION private.sync_profile_from_entitlement()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = ''
AS $$
DECLARE
    best_tier TEXT;
    best_cap  INTEGER;
    best_exp  TIMESTAMPTZ;
BEGIN
    SELECT se.tier, se.active_listing_cap, se.expires_at
    INTO best_tier, best_cap, best_exp
    FROM public.subscriber_entitlements se
    WHERE se.pubkey = NEW.pubkey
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
        WHERE pubkey = NEW.pubkey;
    ELSE
        UPDATE public.profiles
        SET subscription_tier = 'free',
            active_listing_cap = 10,
            subscription_expires_at = NULL
        WHERE pubkey = NEW.pubkey;
    END IF;

    RETURN NEW;
END;
$$;

GRANT EXECUTE ON FUNCTION private.sync_profile_from_entitlement() TO conduit_relay_service;

CREATE TRIGGER trg_sync_profile_entitlement
    AFTER INSERT OR UPDATE ON public.subscriber_entitlements
    FOR EACH ROW EXECUTE FUNCTION private.sync_profile_from_entitlement();

-- 3. Paid / Promoted Product & Merchant Placement Ledger
-- Inert by default until `placement.promoted_slots.enabled = true` in monetization_rules.json.
CREATE TABLE public.paid_placements (
    id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    target_coordinate   TEXT,
    pubkey              TEXT NOT NULL REFERENCES public.profiles(pubkey) ON DELETE CASCADE,
    feed_scope          TEXT NOT NULL DEFAULT 'all',
    placement_label     TEXT NOT NULL DEFAULT 'promoted',
    boost_multiplier    NUMERIC(5, 2) NOT NULL DEFAULT 1.25
                        CHECK (boost_multiplier >= 1.00 AND boost_multiplier <= 10.00),
    priority_order      INTEGER NOT NULL DEFAULT 100,
    status              TEXT NOT NULL DEFAULT 'active'
                        CHECK (status IN ('active', 'paused', 'revoked', 'expired')),
    payment_hash        TEXT REFERENCES public.payment_challenges(payment_hash) ON DELETE SET NULL,
    amount_sats_paid    BIGINT NOT NULL DEFAULT 0 CHECK (amount_sats_paid >= 0),
    starts_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at          TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_paid_placements_active_scope
    ON public.paid_placements (feed_scope, priority_order ASC, expires_at DESC)
    WHERE status = 'active';
CREATE INDEX idx_paid_placements_pubkey ON public.paid_placements (pubkey);
CREATE INDEX idx_paid_placements_payment_hash
    ON public.paid_placements (payment_hash)
    WHERE payment_hash IS NOT NULL;

CREATE TRIGGER trg_paid_placements_updated_at
    BEFORE UPDATE ON public.paid_placements
    FOR EACH ROW EXECUTE FUNCTION private.touch_updated_at();

-- 4. Row-Level Security & Least-Privilege Grants
ALTER TABLE public.monetization_rulesets ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.subscriber_entitlements ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.paid_placements ENABLE ROW LEVEL SECURITY;

GRANT SELECT, INSERT, UPDATE, DELETE ON
    public.monetization_rulesets,
    public.subscriber_entitlements,
    public.paid_placements
TO conduit_relay_service;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO conduit_relay_service;

CREATE POLICY monetization_rulesets_relay_service_all ON public.monetization_rulesets
    FOR ALL
    TO service_role, conduit_relay_service
    USING (true)
    WITH CHECK (true);

CREATE POLICY subscriber_entitlements_relay_service_all ON public.subscriber_entitlements
    FOR ALL
    TO service_role, conduit_relay_service
    USING (true)
    WITH CHECK (true);

CREATE POLICY paid_placements_relay_service_all ON public.paid_placements
    FOR ALL
    TO service_role, conduit_relay_service
    USING (true)
    WITH CHECK (true);

-- Public transparency policy: active promoted placements are visible as 'promoted',
-- while subscriber_entitlements and internal rulesets remain strictly private.
CREATE POLICY paid_placements_public_read ON public.paid_placements
    FOR SELECT
    TO anon, authenticated
    USING (status = 'active' AND expires_at > NOW());

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON
            public.monetization_rulesets,
            public.subscriber_entitlements,
            public.paid_placements
        FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON
            public.monetization_rulesets,
            public.subscriber_entitlements,
            public.paid_placements
        FROM authenticated;
    END IF;
END $$;
