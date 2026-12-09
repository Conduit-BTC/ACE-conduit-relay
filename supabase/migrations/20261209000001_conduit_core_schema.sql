-- ============================================================================
-- Migration 001: Conduit Marketplace Relay Core Schema
-- Target: Supabase PostgreSQL 15/17
-- Architecture:
--   * Khatru Nostr Event Store + NIP-09 Deletion Tombstones
--   * Brainstorm NIP-50 / NIP-85 Web of Trust Cache & Offline Resilience
--   * Updated NIP-99 / Open Markets (30402, 30405, 30406) + Shopping Readiness
--   * PR #15 Three-Layer Event Markets Redesign (NIP-52 + 30409 + 30410)
--   * L402 & ContextVM CEP-8 Payment / Subscription Ledger
--   * NOTE: Custom Domain & Subdomain Resolution intentionally omitted per spec
-- ============================================================================

CREATE SCHEMA IF NOT EXISTS extensions;
CREATE SCHEMA IF NOT EXISTS private;

CREATE EXTENSION IF NOT EXISTS "pgcrypto" WITH SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS "pg_trgm" WITH SCHEMA extensions;

-- Internal timestamp helper kept in unexposed `private` schema per Supabase security rules
CREATE OR REPLACE FUNCTION private.touch_updated_at()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$;

-- ============================================================================
-- 1. Raw Nostr Event Store & NIP-09 Deletion Frontier
-- ============================================================================

CREATE TABLE public.nostr_events (
    id              TEXT PRIMARY KEY CHECK (char_length(id) = 64),
    pubkey          TEXT NOT NULL CHECK (char_length(pubkey) = 64),
    created_at      BIGINT NOT NULL,
    kind            INTEGER NOT NULL CHECK (kind >= 0 AND kind <= 65535),
    d_tag           TEXT NOT NULL DEFAULT '',
    tags            JSONB NOT NULL DEFAULT '[]'::jsonb,
    tag_values      TEXT[] NOT NULL DEFAULT '{}',       -- Indexed entries like 'a:30409:...', 'p:<hex>', 't:coffee', 'd:mug'
    content         TEXT NOT NULL DEFAULT '',
    sig             TEXT NOT NULL CHECK (char_length(sig) = 128),
    origin_relay    TEXT NOT NULL DEFAULT 'conduit',
    ingested_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Replaceable events (NIP-01: kind 0, 3, and 10000..19999) keep one winning revision per (kind, pubkey)
CREATE UNIQUE INDEX idx_nostr_events_replaceable
    ON public.nostr_events (kind, pubkey)
    WHERE (kind IN (0, 3) OR (kind >= 10000 AND kind < 20000));

-- Addressable events (NIP-01: 30000..39999) keep one winning revision per (kind, pubkey, d_tag)
CREATE UNIQUE INDEX idx_nostr_events_addressable
    ON public.nostr_events (kind, pubkey, d_tag)
    WHERE (kind >= 30000 AND kind < 40000);

CREATE INDEX idx_nostr_events_kind_created ON public.nostr_events (kind, created_at DESC);
CREATE INDEX idx_nostr_events_pubkey_created ON public.nostr_events (pubkey, created_at DESC);
CREATE INDEX idx_nostr_events_tag_values ON public.nostr_events USING GIN (tag_values);

-- NIP-09 Deletion Tombstones (kind: 5) so pruned/deleted products, booths, and shipping options
-- never resurrect during Brainstorm reconciliation or out-of-order relay gossip.
CREATE TABLE public.event_deletions (
    id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    deletion_event_id   TEXT NOT NULL CHECK (char_length(deletion_event_id) = 64),
    pubkey              TEXT NOT NULL CHECK (char_length(pubkey) = 64),
    target_event_id     TEXT,                           -- From 'e' tag
    target_coordinate   TEXT,                           -- From 'a' tag (<kind>:<pubkey>:<d>)
    deleted_up_to_ts    BIGINT NOT NULL,                -- Deletion event created_at
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_deletion_target CHECK (target_event_id IS NOT NULL OR target_coordinate IS NOT NULL)
);

CREATE UNIQUE INDEX idx_deletions_event_target
    ON public.event_deletions (pubkey, target_event_id)
    WHERE target_event_id IS NOT NULL;

CREATE UNIQUE INDEX idx_deletions_coord_target
    ON public.event_deletions (pubkey, target_coordinate)
    WHERE target_coordinate IS NOT NULL;

-- ============================================================================
-- 2. Enriched User & Merchant Profiles + Brainstorm WoT Cache
-- ============================================================================

CREATE TABLE public.profiles (
    pubkey                  TEXT PRIMARY KEY CHECK (char_length(pubkey) = 64),
    npub                    TEXT UNIQUE,
    name                    TEXT,
    display_name            TEXT,
    about                   TEXT,
    picture                 TEXT,
    banner                  TEXT,
    website                 TEXT,
    nip05                   TEXT,
    nip05_verified          BOOLEAN NOT NULL DEFAULT FALSE,
    lud16                   TEXT,
    payment_preference      TEXT NOT NULL DEFAULT 'manual'
                            CHECK (payment_preference IN ('manual', 'ecash', 'lud16')),
    linked_social_pubkey    TEXT CHECK (linked_social_pubkey IS NULL OR char_length(linked_social_pubkey) = 64),

    -- Enriched Store Metadata (Conduit Feeds V1 Scope: Merchant Profiles)
    merchant_categories     TEXT[] NOT NULL DEFAULT '{}',
    brainstorm_tags         TEXT[] NOT NULL DEFAULT '{}',
    service_areas           TEXT[] NOT NULL DEFAULT '{}',       -- ISO-3166-1 alpha-2 / ISO-3166-2 codes
    supported_fulfillment   TEXT[] NOT NULL DEFAULT '{}',       -- 'shipping', 'pickup', 'digital'
    return_policy           TEXT,
    cancellation_policy     TEXT,
    fulfillment_terms       TEXT,
    opening_hours           JSONB NOT NULL DEFAULT '{}'::jsonb, -- {timezone, schedule, pickup_locations}

    -- Brainstorm Web of Trust (WoT) Cached Perspective (Conduit ROOT observer in V1)
    wot_observer_pubkey     TEXT,
    wot_score               NUMERIC(6, 4) NOT NULL DEFAULT 0.0000 CHECK (wot_score >= 0 AND wot_score <= 1),
    wot_rank                INTEGER NOT NULL DEFAULT 0 CHECK (wot_rank >= 0 AND wot_rank <= 100),
    wot_followers_count     INTEGER NOT NULL DEFAULT 0,
    wot_muter_count         INTEGER NOT NULL DEFAULT 0,
    wot_reports_count       INTEGER NOT NULL DEFAULT 0,
    wot_zap_sats_recd       BIGINT NOT NULL DEFAULT 0,
    wot_source_relay        TEXT,
    wot_updated_at          TIMESTAMPTZ,

    -- Shared Foundation: Shopping Readiness & Moderation
    has_complete_profile    BOOLEAN NOT NULL DEFAULT FALSE,
    has_valid_lud16         BOOLEAN NOT NULL DEFAULT FALSE,
    has_shipping_or_pickup  BOOLEAN NOT NULL DEFAULT FALSE,
    merchant_shopping_ready BOOLEAN GENERATED ALWAYS AS (
        has_complete_profile AND has_valid_lud16 AND has_shipping_or_pickup
    ) STORED,
    readiness_score         NUMERIC(5, 4) NOT NULL DEFAULT 0.0000,
    policy_status           TEXT NOT NULL DEFAULT 'allowed'
                            CHECK (policy_status IN ('allowed', 'flagged', 'blocked')),
    policy_reason           TEXT,

    -- Conduit Subscription & Quota State
    role                    TEXT NOT NULL DEFAULT 'buyer'
                            CHECK (role IN ('buyer', 'merchant', 'organizer', 'admin')),
    subscription_tier       TEXT NOT NULL DEFAULT 'free'
                            CHECK (subscription_tier IN ('free', 'pro', 'enterprise')),
    subscription_expires_at TIMESTAMPTZ,
    active_listing_cap      INTEGER NOT NULL DEFAULT 10,

    kind0_created_at        BIGINT NOT NULL DEFAULT 0,
    raw_kind0_event         JSONB,

    search_tsv              TSVECTOR GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(display_name, '') || ' ' || coalesce(name, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(nip05, '')), 'B') ||
        setweight(to_tsvector('english', coalesce(about, '')), 'C')
    ) STORED,

    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TRIGGER trg_profiles_updated_at
    BEFORE UPDATE ON public.profiles
    FOR EACH ROW EXECUTE FUNCTION private.touch_updated_at();

CREATE INDEX idx_profiles_wot_ready
    ON public.profiles (merchant_shopping_ready DESC, wot_score DESC, readiness_score DESC)
    WHERE policy_status = 'allowed';
CREATE INDEX idx_profiles_categories ON public.profiles USING GIN (merchant_categories);
CREATE INDEX idx_profiles_brainstorm_tags ON public.profiles USING GIN (brainstorm_tags);
CREATE INDEX idx_profiles_service_areas ON public.profiles USING GIN (service_areas);
CREATE INDEX idx_profiles_search_tsv ON public.profiles USING GIN (search_tsv);
CREATE INDEX idx_profiles_linked_social ON public.profiles (linked_social_pubkey) WHERE linked_social_pubkey IS NOT NULL;

-- Multi-observer NIP-85 Trusted Assertions cache (supports Conduit ROOT observer + custom shopper PoVs)
CREATE TABLE public.wot_assertions_cache (
    observer_pubkey     TEXT NOT NULL CHECK (char_length(observer_pubkey) = 64),
    subject_pubkey      TEXT NOT NULL CHECK (char_length(subject_pubkey) = 64),
    wot_rank            INTEGER NOT NULL DEFAULT 0 CHECK (wot_rank >= 0 AND wot_rank <= 100),
    wot_score           NUMERIC(6, 4) NOT NULL DEFAULT 0.0000,
    followers_count     INTEGER NOT NULL DEFAULT 0,
    muter_count         INTEGER NOT NULL DEFAULT 0,
    reports_count       INTEGER NOT NULL DEFAULT 0,
    zap_sats_recd       BIGINT NOT NULL DEFAULT 0,
    source_relay        TEXT NOT NULL,
    assertion_created_at BIGINT NOT NULL DEFAULT 0,
    raw_event           JSONB,
    fetched_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at          TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '6 hours'),
    PRIMARY KEY (observer_pubkey, subject_pubkey)
);

CREATE INDEX idx_wot_assertions_subject ON public.wot_assertions_cache (subject_pubkey);
CREATE INDEX idx_wot_assertions_rank ON public.wot_assertions_cache (observer_pubkey, wot_score DESC);

-- ============================================================================
-- 3. Open Markets Shipping Options (kind: 30406) & Product Listings (kind: 30402)
-- ============================================================================

CREATE TABLE public.shipping_options (
    coordinate          TEXT PRIMARY KEY,               -- '30406:<pubkey>:<d_tag>'
    event_id            TEXT UNIQUE NOT NULL CHECK (char_length(event_id) = 64),
    pubkey              TEXT NOT NULL REFERENCES public.profiles(pubkey) ON DELETE CASCADE,
    d_tag               TEXT NOT NULL,
    title               TEXT NOT NULL,
    description         TEXT NOT NULL DEFAULT '',
    service             TEXT NOT NULL CHECK (service IN ('standard', 'express', 'overnight', 'pickup')),
    base_price_amount   NUMERIC(18, 8) NOT NULL DEFAULT 0,
    base_price_currency TEXT NOT NULL DEFAULT 'USD',
    carrier             TEXT,
    countries           TEXT[] NOT NULL DEFAULT '{}',   -- ISO 3166-1 alpha-2 ('US', 'CA', ...)
    regions             TEXT[] NOT NULL DEFAULT '{}',   -- ISO 3166-2 ('US-TX', 'CA-ON', ...)
    duration_min        INTEGER,
    duration_max        INTEGER,
    duration_unit       TEXT CHECK (duration_unit IS NULL OR duration_unit IN ('H', 'D', 'W')),
    pickup_location     TEXT,
    geohash             TEXT,
    constraints_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    origin_relay        TEXT NOT NULL DEFAULT 'conduit',
    event_created_at    BIGINT NOT NULL,
    raw_event           JSONB NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (pubkey, d_tag)
);

CREATE INDEX idx_shipping_pubkey ON public.shipping_options (pubkey);
CREATE INDEX idx_shipping_countries ON public.shipping_options USING GIN (countries);
CREATE INDEX idx_shipping_regions ON public.shipping_options USING GIN (regions);

CREATE TABLE public.marketplace_listings (
    coordinate              TEXT PRIMARY KEY,           -- '30402:<pubkey>:<d_tag>'
    event_id                TEXT UNIQUE NOT NULL CHECK (char_length(event_id) = 64),
    pubkey                  TEXT NOT NULL REFERENCES public.profiles(pubkey) ON DELETE CASCADE,
    d_tag                   TEXT NOT NULL,
    title                   TEXT NOT NULL,
    summary                 TEXT,
    content                 TEXT NOT NULL DEFAULT '',

    -- Open Markets NIP-99 Extension Classification
    product_type            TEXT NOT NULL DEFAULT 'simple'
                            CHECK (product_type IN ('simple', 'variable', 'variation')),
    product_format          TEXT NOT NULL DEFAULT 'digital'
                            CHECK (product_format IN ('digital', 'physical')),
    parent_coordinate       TEXT,                       -- '30402:<pubkey>:<parent_d>' when product_type = 'variation'
    collection_coordinates  TEXT[] NOT NULL DEFAULT '{}',-- '30405:<pubkey>:<d>'
    visibility              TEXT NOT NULL DEFAULT 'on-sale'
                            CHECK (visibility IN ('on-sale', 'pre-order', 'hidden')),
    status                  TEXT NOT NULL DEFAULT 'active'
                            CHECK (status IN ('active', 'sold', 'draft', 'hidden')),
    stock                   INTEGER CHECK (stock IS NULL OR stock >= 0),

    price_amount            NUMERIC(18, 8) NOT NULL CHECK (price_amount >= 0),
    price_currency          TEXT NOT NULL DEFAULT 'SAT',
    price_frequency         TEXT,

    images                  JSONB NOT NULL DEFAULT '[]'::jsonb, -- [{url, dimensions, order}]
    image_urls              TEXT[] NOT NULL DEFAULT '{}',
    specs                   JSONB NOT NULL DEFAULT '{}'::jsonb,
    weight_value            NUMERIC(12, 4),
    weight_unit             TEXT,
    dimensions              TEXT,
    location                TEXT,
    geohash                 TEXT,
    categories              TEXT[] NOT NULL DEFAULT '{}',

    -- Resolved Fulfillment & Geo-Eligibility (Shared Foundation Shopper Filtering)
    shipping_option_refs    JSONB NOT NULL DEFAULT '[]'::jsonb, -- [{coordinate, extra_cost}]
    shippable_countries     TEXT[] NOT NULL DEFAULT '{}',       -- Denormalized from shipping_options; '*' if worldwide/digital
    shippable_regions       TEXT[] NOT NULL DEFAULT '{}',
    supports_pickup         BOOLEAN NOT NULL DEFAULT FALSE,

    -- Shopping Readiness & Moderation
    has_images              BOOLEAN NOT NULL DEFAULT FALSE,
    has_valid_variants      BOOLEAN NOT NULL DEFAULT TRUE,
    has_valid_fulfillment   BOOLEAN NOT NULL DEFAULT FALSE,
    product_shopping_ready  BOOLEAN GENERATED ALWAYS AS (
        has_images AND has_valid_variants AND has_valid_fulfillment
    ) STORED,
    readiness_score         NUMERIC(5, 4) NOT NULL DEFAULT 0.0000,
    policy_status           TEXT NOT NULL DEFAULT 'allowed'
                            CHECK (policy_status IN ('allowed', 'flagged', 'blocked')),
    policy_reason           TEXT,

    -- Reconciliation & Origin Tracking
    origin_relay            TEXT NOT NULL DEFAULT 'conduit',
    reconciled_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    event_created_at        BIGINT NOT NULL,
    raw_event               JSONB NOT NULL,

    search_tsv              TSVECTOR GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(title, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(summary, '')), 'B') ||
        setweight(to_tsvector('english', coalesce(content, '')), 'C')
    ) STORED,

    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (pubkey, d_tag)
);

CREATE TRIGGER trg_listings_updated_at
    BEFORE UPDATE ON public.marketplace_listings
    FOR EACH ROW EXECUTE FUNCTION private.touch_updated_at();

CREATE INDEX idx_listings_pubkey ON public.marketplace_listings (pubkey);
CREATE INDEX idx_listings_parent ON public.marketplace_listings (parent_coordinate) WHERE parent_coordinate IS NOT NULL;
CREATE INDEX idx_listings_discover
    ON public.marketplace_listings (product_shopping_ready DESC, readiness_score DESC, event_created_at DESC)
    WHERE status = 'active' AND visibility <> 'hidden' AND policy_status = 'allowed';
CREATE INDEX idx_listings_categories ON public.marketplace_listings USING GIN (categories);
CREATE INDEX idx_listings_countries ON public.marketplace_listings USING GIN (shippable_countries);
CREATE INDEX idx_listings_search_tsv ON public.marketplace_listings USING GIN (search_tsv);

-- ============================================================================
-- 4. Three-Layer Event Markets Redesign (NIP-52 + kind:30409 + kind:30410)
-- ============================================================================

-- Layer 1: NIP-52 Schedule Occurrences & Series Calendars (31922, 31923, 31924)
CREATE TABLE public.calendar_occurrences (
    coordinate          TEXT PRIMARY KEY,               -- '<31922|31923|31924>:<organizer_pubkey>:<d_tag>'
    event_id            TEXT UNIQUE NOT NULL CHECK (char_length(event_id) = 64),
    organizer_pubkey    TEXT NOT NULL REFERENCES public.profiles(pubkey) ON DELETE CASCADE,
    kind                INTEGER NOT NULL CHECK (kind IN (31922, 31923, 31924)),
    d_tag               TEXT NOT NULL,
    title               TEXT NOT NULL,
    summary             TEXT,
    description         TEXT NOT NULL DEFAULT '',
    start_ts            BIGINT,                         -- Unix timestamp (inclusive)
    end_ts              BIGINT,                         -- Unix timestamp (exclusive; required for 31923)
    timezone            TEXT,
    location            TEXT NOT NULL DEFAULT '',
    geohash             TEXT,
    status              TEXT NOT NULL DEFAULT 'active'
                        CHECK (status IN ('active', 'cancelled')),
    member_coordinates  TEXT[] NOT NULL DEFAULT '{}',   -- Populated for kind:31924 recurring calendars
    event_created_at    BIGINT NOT NULL,
    raw_event           JSONB NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (kind, organizer_pubkey, d_tag)
);

CREATE INDEX idx_occurrences_organizer ON public.calendar_occurrences (organizer_pubkey);
CREATE INDEX idx_occurrences_window ON public.calendar_occurrences (start_ts ASC, end_ts ASC) WHERE status = 'active';
CREATE INDEX idx_occurrences_members ON public.calendar_occurrences USING GIN (member_coordinates);

-- Layer 2: Market & Roster Layer (kind: 30409)
CREATE TABLE public.event_markets (
    coordinate          TEXT PRIMARY KEY,               -- '30409:<organizer_pubkey>:<d_tag>'
    event_id            TEXT UNIQUE NOT NULL CHECK (char_length(event_id) = 64),
    organizer_pubkey    TEXT NOT NULL REFERENCES public.profiles(pubkey) ON DELETE CASCADE,
    d_tag               TEXT NOT NULL,
    title               TEXT NOT NULL,
    description         TEXT NOT NULL DEFAULT '',
    status              TEXT NOT NULL DEFAULT 'open'
                        CHECK (status IN ('open', 'closed')),
    schedule_coordinate TEXT NOT NULL,                  -- '<31922|31923|31924>:<organizer_pubkey>:<schedule_d>'

    -- Collection & Settlement Modes (PR #15 Redesign: direct | split | custodial)
    collection_mode     TEXT NOT NULL DEFAULT 'direct'
                        CHECK (collection_mode IN ('direct', 'split', 'custodial')),
    collection_policy   TEXT NOT NULL DEFAULT 'optional'
                        CHECK (collection_policy IN ('optional', 'required')),
    collection_rate_bps INTEGER NOT NULL DEFAULT 0 CHECK (collection_rate_bps >= 0 AND collection_rate_bps <= 10000),
    collection_terms    TEXT NOT NULL DEFAULT '',

    -- Admitted Roster: [{pubkey, handoff, pickup_label}]
    admitted_merchants  JSONB NOT NULL DEFAULT '[]'::jsonb,
    admitted_pubkeys    TEXT[] NOT NULL DEFAULT '{}',

    policy_status       TEXT NOT NULL DEFAULT 'allowed'
                        CHECK (policy_status IN ('allowed', 'flagged', 'blocked')),
    event_created_at    BIGINT NOT NULL,
    raw_event           JSONB NOT NULL,

    search_tsv          TSVECTOR GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(title, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(description, '')), 'B')
    ) STORED,

    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (organizer_pubkey, d_tag)
);

CREATE INDEX idx_event_markets_organizer ON public.event_markets (organizer_pubkey);
CREATE INDEX idx_event_markets_schedule ON public.event_markets (schedule_coordinate);
CREATE INDEX idx_event_markets_admitted ON public.event_markets USING GIN (admitted_pubkeys);
CREATE INDEX idx_event_markets_search ON public.event_markets USING GIN (search_tsv);

-- Layer 3: Merchant Booth & Offer Layer (kind: 30410)
CREATE TABLE public.merchant_booths (
    coordinate              TEXT PRIMARY KEY,           -- '30410:<merchant_pubkey>:<market_d>:<occurrence_d>'
    event_id                TEXT UNIQUE NOT NULL CHECK (char_length(event_id) = 64),
    merchant_pubkey         TEXT NOT NULL REFERENCES public.profiles(pubkey) ON DELETE CASCADE,
    d_tag                   TEXT NOT NULL,
    market_coordinate       TEXT NOT NULL,              -- '30409:<organizer_pubkey>:<market_d>'
    occurrence_coordinate   TEXT NOT NULL,              -- '<31922|31923>:<organizer_pubkey>:<occurrence_d>'
    occurrence_event_id     TEXT,

    -- Deterministic Prune-Safe Terms Verification:
    -- SHA256([start, end, location, collection_mode, collection_policy, rate_bps])
    terms_hash              TEXT NOT NULL CHECK (char_length(terms_hash) = 64),
    terms_valid             BOOLEAN NOT NULL DEFAULT TRUE,

    status                  TEXT NOT NULL DEFAULT 'accepted'
                            CHECK (status IN ('accepted', 'declined')),
    handoff_mode            TEXT CHECK (handoff_mode IS NULL OR handoff_mode IN ('merchant_present', 'organizer_handoff')),
    pickup_label            TEXT,

    collection_mode         TEXT CHECK (collection_mode IS NULL OR collection_mode IN ('direct', 'split', 'custodial')),
    collection_policy       TEXT CHECK (collection_policy IS NULL OR collection_policy IN ('optional', 'required')),
    collection_rate_bps     INTEGER CHECK (collection_rate_bps IS NULL OR (collection_rate_bps >= 0 AND collection_rate_bps <= 10000)),
    collection_terms        TEXT,

    event_created_at        BIGINT NOT NULL,
    raw_event               JSONB NOT NULL,
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (merchant_pubkey, d_tag)
);

CREATE INDEX idx_booths_market_occurrence
    ON public.merchant_booths (market_coordinate, occurrence_coordinate, merchant_pubkey)
    WHERE status = 'accepted' AND terms_valid = TRUE;
CREATE INDEX idx_booths_merchant ON public.merchant_booths (merchant_pubkey);

-- Normalized SKU Offer Rows inside a Merchant Booth (kind: 30410 `item` tags)
CREATE TABLE public.booth_offers (
    booth_coordinate        TEXT NOT NULL REFERENCES public.merchant_booths(coordinate) ON DELETE CASCADE,
    product_coordinate      TEXT NOT NULL,              -- '30402:<merchant_pubkey>:<product_d>'
    market_coordinate       TEXT NOT NULL,
    occurrence_coordinate   TEXT NOT NULL,
    merchant_pubkey         TEXT NOT NULL REFERENCES public.profiles(pubkey) ON DELETE CASCADE,
    quantity                INTEGER CHECK (quantity IS NULL OR quantity >= 0), -- NULL = subject to confirmation; 0 = sold out
    override_price_amount   NUMERIC(18, 8) CHECK (override_price_amount IS NULL OR override_price_amount >= 0),
    override_price_currency TEXT,
    override_price_frequency TEXT,
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (booth_coordinate, product_coordinate)
);

CREATE INDEX idx_booth_offers_catalog ON public.booth_offers (market_coordinate, occurrence_coordinate);
CREATE INDEX idx_booth_offers_product ON public.booth_offers (product_coordinate);
CREATE INDEX idx_booth_offers_merchant ON public.booth_offers (merchant_pubkey);

-- ============================================================================
-- 5. Brainstorm Search Cache, Predefined Categories, Tags & Social Signals
-- ============================================================================

CREATE TABLE public.brainstorm_search_cache (
    query_hash          TEXT PRIMARY KEY,               -- SHA256(scope|observer|normalized_query|filters)
    scope               TEXT NOT NULL DEFAULT 'all'
                        CHECK (scope IN ('all', 'products', 'merchants', 'events', 'category', 'ws_nip50')),
    observer_pubkey     TEXT NOT NULL,
    raw_query           TEXT NOT NULL,
    filter_json         JSONB NOT NULL DEFAULT '{}'::jsonb,
    matched_event_ids   TEXT[] NOT NULL DEFAULT '{}',   -- Ordered by Brainstorm WoT relevance
    matched_coordinates TEXT[] NOT NULL DEFAULT '{}',
    matched_pubkeys     TEXT[] NOT NULL DEFAULT '{}',   -- Cached Conduit user & merchant profile hits
    source_relay        TEXT NOT NULL,
    fetched_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at          TIMESTAMPTZ NOT NULL,           -- Fresh TTL (e.g. 15m)
    stale_until         TIMESTAMPTZ NOT NULL            -- Long-lived disaster fallback (e.g. 30d if Brainstorm disappears)
);

CREATE INDEX idx_brainstorm_cache_expires ON public.brainstorm_search_cache (expires_at);
CREATE INDEX idx_brainstorm_cache_stale ON public.brainstorm_search_cache (stale_until);

-- Predefined Brainstorm Category Feeds (Conduit Feeds V1 Scope: Categories)
CREATE TABLE public.category_feeds (
    slug                        TEXT PRIMARY KEY,
    display_name                TEXT NOT NULL,
    description                 TEXT,
    brainstorm_query            TEXT NOT NULL,
    sort_order                  INTEGER NOT NULL DEFAULT 100,
    is_active                   BOOLEAN NOT NULL DEFAULT TRUE,
    cached_listing_coordinates  TEXT[] NOT NULL DEFAULT '{}',
    last_preloaded_at           TIMESTAMPTZ,
    created_at                  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at                  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- NIP-32 Labels / Store & Product Tagging (kind: 1985)
CREATE TABLE public.entity_tags (
    event_id                TEXT PRIMARY KEY CHECK (char_length(event_id) = 64),
    author_pubkey           TEXT NOT NULL CHECK (char_length(author_pubkey) = 64),
    namespace               TEXT NOT NULL DEFAULT 'conduit.store',
    label                   TEXT NOT NULL,
    target_pubkey           TEXT,
    target_coordinate       TEXT,
    relayed_to_brainstorm   BOOLEAN NOT NULL DEFAULT FALSE,
    event_created_at        BIGINT NOT NULL,
    raw_event               JSONB NOT NULL,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_entity_tags_target_pk ON public.entity_tags (target_pubkey) WHERE target_pubkey IS NOT NULL;
CREATE INDEX idx_entity_tags_target_coord ON public.entity_tags (target_coordinate) WHERE target_coordinate IS NOT NULL;
CREATE INDEX idx_entity_tags_author ON public.entity_tags (author_pubkey);

-- Follow Graph Cache (kind: 3) for Connected / Followed Merchants Feed
CREATE TABLE public.user_follows (
    follower_pubkey TEXT NOT NULL CHECK (char_length(follower_pubkey) = 64),
    followed_pubkey TEXT NOT NULL CHECK (char_length(followed_pubkey) = 64),
    event_created_at BIGINT NOT NULL,
    PRIMARY KEY (follower_pubkey, followed_pubkey)
);

CREATE INDEX idx_user_follows_followed ON public.user_follows (followed_pubkey);

-- Social & Activity Signals (Likes kind:7, Comments kind:1111, Zaps kind:9735)
CREATE TABLE public.social_signals (
    target_key          TEXT PRIMARY KEY,               -- Pubkey (hex) or addressable coordinate
    likes_count         INTEGER NOT NULL DEFAULT 0,
    comments_count      INTEGER NOT NULL DEFAULT 0,
    reposts_count       INTEGER NOT NULL DEFAULT 0,
    zaps_count          INTEGER NOT NULL DEFAULT 0,
    zaps_sats_total     BIGINT NOT NULL DEFAULT 0,
    recent_activity_at  TIMESTAMPTZ,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Upstream Relay Sync Watermarks & Circuit Breaker State
CREATE TABLE public.relay_sync_state (
    relay_url               TEXT PRIMARY KEY,
    role                    TEXT NOT NULL DEFAULT 'brainstorm_search',
    last_synced_at          TIMESTAMPTZ,
    last_cursor_ts          BIGINT NOT NULL DEFAULT 0,
    is_healthy              BOOLEAN NOT NULL DEFAULT TRUE,
    circuit_open_until      TIMESTAMPTZ,
    consecutive_failures    INTEGER NOT NULL DEFAULT 0,
    last_error              TEXT,
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ============================================================================
-- 6. Unified L402 & ContextVM CEP-8 Payment / Subscription Ledger
-- ============================================================================

CREATE TABLE public.payment_challenges (
    payment_hash        TEXT PRIMARY KEY,
    macaroon_id         TEXT UNIQUE NOT NULL,
    rail                TEXT NOT NULL CHECK (rail IN ('l402', 'contextvm_cep8')),
    provider            TEXT NOT NULL CHECK (provider IN ('lnbits', 'nwc')),
    payer_pubkey        TEXT REFERENCES public.profiles(pubkey) ON DELETE SET NULL,
    capability          TEXT NOT NULL,                  -- 'subscription_pro', 'tool:bulk_wot_export', 'feed:firehose'
    amount_sats         BIGINT NOT NULL CHECK (amount_sats > 0),
    bolt11_invoice      TEXT NOT NULL,
    preimage            TEXT,
    status              TEXT NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending', 'settled', 'consumed', 'expired', 'failed')),
    request_event_id    TEXT,                           -- ContextVM kind:25910 correlation 'e' tag
    invocation_hash     TEXT,                           -- ContextVM CEP-8 explicit_gating canonical method+params hash
    expires_at          TIMESTAMPTZ NOT NULL,
    settled_at          TIMESTAMPTZ,
    consumed_at         TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_payments_payer_status ON public.payment_challenges (payer_pubkey, status);
CREATE INDEX idx_payments_invocation ON public.payment_challenges (payer_pubkey, invocation_hash, status)
    WHERE invocation_hash IS NOT NULL;

CREATE TABLE public.contextvm_sessions (
    client_pubkey       TEXT PRIMARY KEY CHECK (char_length(client_pubkey) = 64),
    payment_interaction TEXT NOT NULL DEFAULT 'transparent'
                        CHECK (payment_interaction IN ('transparent', 'explicit_gating')),
    supported_pmis      TEXT[] NOT NULL DEFAULT '{}',
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ============================================================================
-- 7. Security-Invoker Read Views for Validated Event Catalogs
-- ============================================================================
-- Postgres 15+ security_invoker = true ensures views NEVER bypass Row Level Security.

CREATE OR REPLACE VIEW public.v_verified_event_catalog
WITH (security_invoker = true) AS
SELECT
    em.coordinate AS market_coordinate,
    em.d_tag AS market_d,
    em.title AS market_title,
    em.organizer_pubkey,
    em.collection_mode,
    em.collection_rate_bps,
    occ.coordinate AS occurrence_coordinate,
    occ.d_tag AS occurrence_d,
    occ.title AS occurrence_title,
    occ.start_ts,
    occ.end_ts,
    occ.location AS occurrence_location,
    mb.coordinate AS booth_coordinate,
    mb.event_id AS booth_event_id,
    mb.merchant_pubkey,
    mb.handoff_mode,
    mb.pickup_label,
    mb.terms_hash,
    bo.product_coordinate,
    bo.quantity AS event_quantity,
    COALESCE(bo.override_price_amount, ml.price_amount) AS effective_price_amount,
    COALESCE(bo.override_price_currency, ml.price_currency) AS effective_price_currency,
    COALESCE(bo.override_price_frequency, ml.price_frequency) AS effective_price_frequency,
    (bo.override_price_amount IS NOT NULL) AS is_event_price_override,
    ml.title AS product_title,
    ml.summary AS product_summary,
    ml.product_type,
    ml.product_format,
    ml.image_urls,
    ml.product_shopping_ready,
    p.display_name AS merchant_display_name,
    p.name AS merchant_name,
    p.picture AS merchant_picture,
    p.wot_score AS merchant_wot_score,
    p.merchant_shopping_ready
FROM public.event_markets em
JOIN public.merchant_booths mb
    ON mb.market_coordinate = em.coordinate
   AND mb.status = 'accepted'
   AND mb.terms_valid = TRUE
JOIN public.calendar_occurrences occ
    ON occ.coordinate = mb.occurrence_coordinate
   AND occ.status = 'active'
JOIN public.booth_offers bo
    ON bo.booth_coordinate = mb.coordinate
JOIN public.marketplace_listings ml
    ON ml.coordinate = bo.product_coordinate
   AND ml.status = 'active'
   AND ml.policy_status = 'allowed'
JOIN public.profiles p
    ON p.pubkey = mb.merchant_pubkey
   AND p.policy_status = 'allowed'
WHERE em.status = 'open'
  AND em.policy_status = 'allowed'
  AND mb.merchant_pubkey = ANY(em.admitted_pubkeys);
