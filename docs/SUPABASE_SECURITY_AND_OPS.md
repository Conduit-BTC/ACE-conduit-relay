# ACE Relay — Supabase Schema, Paid Subscriber Controls & Security Operations

## 1. Installing & Verifying the Schema in Supabase

### Option A: Hosted Supabase Project Deployment (Recommended)
```bash
supabase login
supabase projects create storm-relay --org-id <YOUR_ORG_ID> --region us-east-1 --db-password '<STRONG_DB_PASSWORD>'
supabase link --project-ref <YOUR_PROJECT_REF>
supabase db push --linked
supabase db query --linked -f supabase/seed.sql
supabase db advisors --linked --type security --level info
```

Create a dedicated least-privilege login role for ACE Relay (recommended over connecting as `postgres`):
```sql
CREATE ROLE conduit_relay_app WITH LOGIN PASSWORD 'GENERATE_STRONG_RANDOM_PASSWORD';
GRANT conduit_relay_service TO conduit_relay_app;
```

Configure `.env` (`chmod 600 .env`) using your **Supavisor Transaction Pooler (`:6543`)** endpoint (`<role>.<project_ref>` username format):
```env
DATABASE_URL="postgres://conduit_relay_app.<YOUR_PROJECT_REF>:PASSWORD@aws-2-us-east-1.pooler.supabase.com:6543/postgres?sslmode=require"
DB_POOL_MODE="transaction"
```

### Option B: Local Development with Supabase CLI & Docker
```bash
supabase start
supabase db reset
supabase db advisors
```

---

## 2. Paid Subscriber, Placement & Payment Ledger Table Structure

The diagram below shows how **paid subscribers**, **Lightning payment challenges (L402 & ContextVM CEP-8)**, **JSON monetization rulesets**, and **promoted placements** connect to `public.profiles` and `public.marketplace_listings` in Supabase:

```mermaid
erDiagram
    PROFILES ||--o{ SUBSCRIBER_ENTITLEMENTS : "holds subscriptions"
    PROFILES ||--o{ PAYMENT_CHALLENGES : "pays L402 / CEP-8"
    PROFILES ||--o{ MARKETPLACE_LISTINGS : "publishes (capped by active_listing_cap)"
    PROFILES ||--o{ PAID_PLACEMENTS : "sponsors (requires wot_score >= min_wot)"
    PAYMENT_CHALLENGES ||--o| SUBSCRIBER_ENTITLEMENTS : "settles upgrade"
    PAYMENT_CHALLENGES ||--o| PAID_PLACEMENTS : "settles boost"

    PROFILES {
        text pubkey PK "64-char hex Nostr pubkey"
        numeric wot_score "Brainstorm WoT [0..1]"
        boolean merchant_shopping_ready "Generated readiness flag"
        text role "buyer | merchant | organizer | admin"
        text subscription_tier "Synced from subscriber_entitlements"
        integer active_listing_cap "Synced quota (e.g. 25 / 250 / 5000)"
        timestamptz subscription_expires_at "Synced active expiry"
        text policy_status "allowed | flagged | blocked"
    }

    SUBSCRIBER_ENTITLEMENTS {
        bigint id PK
        text pubkey FK "References profiles(pubkey)"
        text tier "pro | enterprise | custom JSON tier"
        text status "active | paused | revoked | expired"
        integer active_listing_cap "Quota granted by tier"
        text_array entitled_capabilities "e.g. feed:firehose, wot:export, *"
        numeric placement_boost "Ranking multiplier (>= 1.00)"
        text payment_hash FK "References payment_challenges"
        text source "Grant origin"
        text external_subscription_id "Optional upstream reference"
        timestamptz starts_at
        timestamptz expires_at
    }

    PAYMENT_CHALLENGES {
        text payment_hash PK "SHA256(preimage) 64-hex"
        text macaroon_id UK "Root macaroon identifier"
        text rail "l402 | contextvm_cep8"
        text provider "lnbits | nwc"
        text payer_pubkey FK "Optional bound payer pubkey"
        text capability "subscription_pro | wot_export | ..."
        bigint amount_sats "Invoice amount (> 0)"
        text bolt11_invoice "BOLT11 payment request"
        text preimage "32-byte hex proof on settlement"
        text status "pending | settled | consumed | expired | failed"
        timestamptz expires_at
        timestamptz consumed_at "Single-use atomic lock timestamp"
    }

    PAID_PLACEMENTS {
        bigint id PK
        text target_coordinate "30402:<pubkey>:<d>"
        text pubkey FK "References profiles(pubkey)"
        text feed_scope "all | favorites | search | custom"
        text placement_label "promoted"
        numeric boost_multiplier
        text status "active | paused | revoked | expired"
        text payment_hash FK "References payment_challenges"
        bigint amount_sats_paid
        timestamptz expires_at
    }

    MONETIZATION_RULESETS {
        text id PK "Ruleset identifier"
        integer version
        boolean is_active "Partial unique index (max 1 TRUE)"
        jsonb rules_json "Tiers, capabilities, delivery & placement rules"
        timestamptz updated_at
    }
```

### Automatic Trigger Synchronization (`private.sync_profile_from_entitlement`)
Whenever ACE Relay (via L402 / ContextVM) **or** an operator in **Supabase Studio Table Editor** inserts, updates, or deletes a row in `public.subscriber_entitlements`, the PostgreSQL trigger `trg_sync_profile_entitlement` (`private.sync_profile_from_entitlement()`, pinned with `SET search_path = ''`) automatically recalculates the highest active unexpired entitlement for that `pubkey` and updates `profiles.subscription_tier`, `profiles.active_listing_cap`, and `profiles.subscription_expires_at` — or reverts the account cleanly to `'free'` (`cap = 25`) when `status` is changed to `'revoked'` or `'paused'` or the entitlement is deleted.

### Grant sources and subscription references

| Source | Origin |
|---|---|
| `l402`, `contextvm_cep8` | Direct Lightning purchases |
| `turnkey_account` | Managed subscription through Conduit |
| `self_hosted_account` | Self-hosted subscription through Conduit |
| `admin_grant`, `promo`, `partner`, `internal`, `trial` | Manual, promotional, partner, internal or trial grant |

For account grants, supply the opaque Conduit billing reference in `external_subscription_id`. Leave it null for independent grants. Keep payment details and personal data in the billing system. Source records provenance only. The tier, quota, capabilities, dates and status still control access.

Each store pubkey gets its own grant and quota. A managed subscription can cover several pubkeys with the same reference. To find all grants for a subscription, filter by **both** source and reference. To change a single store, also filter by pubkey and the intended grant ID. A reference can recur in renewal history.

```sql
SELECT id, pubkey, tier, status, expires_at
FROM public.subscriber_entitlements
WHERE source = 'turnkey_account' AND external_subscription_id = 'sub_123';
```

### Common Admin SQL Controls in Supabase Studio

* **Comp / Grant a 90-day Pro or Enterprise subscription manually**:
  ```sql
  INSERT INTO public.profiles (pubkey) VALUES ('<64_HEX_PUBKEY>') ON CONFLICT DO NOTHING;
  INSERT INTO public.subscriber_entitlements (
      pubkey, tier, status, active_listing_cap, entitled_capabilities, source, notes, expires_at
  ) VALUES (
      '<64_HEX_PUBKEY>', 'pro', 'active', 250,
      ARRAY['feed:firehose', 'wot:export', 'feed:custom:verified_ready'],
      'admin_grant', 'Founding merchant onboarding grant', NOW() + INTERVAL '90 days'
  );
  ```
* **Immediately revoke a subscriber's paid access & reset listing quota**:
  ```sql
  UPDATE public.subscriber_entitlements
  SET status = 'revoked', notes = 'Revoked by admin'
  WHERE pubkey = '<64_HEX_PUBKEY>' AND status = 'active';
  ```

---

## 3. Supabase Row-Level Security (RLS) & Role Boundary Diagram

```mermaid
flowchart LR
    subgraph PublicDataAPI["Supabase PostgREST Data API (Publishable / Anon Key)"]
        Anon["anon / authenticated Roles<br/>(INSERT/UPDATE/DELETE/TRUNCATE Revoked)"]
    end

    subgraph RelayBackend["ACE Relay Go Process (:6543 Transaction Pooler)"]
        AppRole["conduit_relay_app.<PROJECT_REF><br/>inherits conduit_relay_service"]
    end

    subgraph PublicTables["Public Catalog Tables (RLS Enabled)"]
        Cat["profiles, marketplace_listings, shipping_options,<br/>calendar_occurrences, event_markets, merchant_booths,<br/>booth_offers, v_verified_event_catalog (security_invoker),<br/>category_feeds, entity_tags, social_signals, paid_placements"]
        Events["nostr_events<br/>(RLS filters out kind:1059, kind:4 & 13–17 private messages!)"]
    end

    subgraph PrivateLedger["Protected Internal & Money Tables (RLS Enabled)"]
        Sec["payment_challenges, subscriber_entitlements,<br/>monetization_rulesets, contextvm_sessions,<br/>brainstorm_search_cache, user_follows, relay_sync_state"]
    end

    Anon -->|"SELECT allowed/active rows only"| Cat
    Anon -->|"SELECT public kinds only (NO 1059 / 4 / 13–17)"| Events
    Anon -.->|"DENIED (0 rows)"| Sec

    AppRole -->|"Full CRUD via conduit_relay_service RLS"| Cat
    AppRole -->|"Full CRUD (NIP-42 gated on WS)"| Events
    AppRole -->|"Full CRUD (Atomic L402 & Subscriber Sync)"| Sec
```

---

## 4. Full 21-Table + View Schema Inventory

| # | Table / View | Purpose | PostgREST (`anon`/`authenticated`) Policy |
| :--- | :--- | :--- | :--- |
| 1 | `public.nostr_events` | Raw signed Nostr event store (replaceable & addressable partial unique indexes) | `SELECT` public kinds only (**blocks `kind: 1059`, `4`, and `13`–`17`**) |
| 2 | `public.event_deletions` | NIP-09 (`kind: 5`) tombstones preventing pruned items from resurrecting | `SELECT` only |
| 3 | `public.profiles` | Enriched user/merchant profiles, shopping readiness, WoT score & synced tier cap | `SELECT` where `policy_status = 'allowed'` |
| 4 | `public.wot_assertions_cache` | Multi-observer NIP-85 (`kind: 30382`) trust assertions cache | `SELECT` only |
| 5 | `public.shipping_options` | Open Markets `kind: 30406` shipping & pickup policies | `SELECT` only |
| 6 | `public.marketplace_listings` | Updated NIP-99 `kind: 30402` listings, geo-eligibility, readiness & `search_tsv` | `SELECT` active, non-hidden, `allowed` rows |
| 7 | `public.calendar_occurrences` | Layer 1 NIP-52 (`31922`, `31923`, `31924`) occurrences & series | `SELECT` active rows |
| 8 | `public.event_markets` | Layer 2 (`kind: 30409`) organizer rosters & `direct\|split\|custodial` fee terms | `SELECT` `allowed` rows |
| 9 | `public.merchant_booths` | Layer 3 (`kind: 30410`) per-occurrence booths with `terms_hash` & `terms_valid` | `SELECT` `accepted` AND `terms_valid = TRUE` |
| 10 | `public.booth_offers` | Per-occurrence SKU quantities & optional event price overrides | `SELECT` only |
| 11 | `public.v_verified_event_catalog` | `security_invoker = true` 3-layer verified event catalog view | Inherits underlying table RLS |
| 12 | `public.category_feeds` | Predefined Brainstorm category searches warmed by background preloader | `SELECT` active categories |
| 13 | `public.entity_tags` | NIP-32 (`kind: 1985`) store & product tags relayed to Brainstorm | `SELECT` only |
| 14 | `public.social_signals` | Aggregated reactions (`7`), comments (`1111`), and zaps (`9735`) | `SELECT` only |
| 15 | `public.paid_placements` | WoT-guarded promoted product/merchant slots (`promoted` disclosure) | `SELECT` active unexpired rows |
| 16 | `public.subscriber_entitlements` | Paid subscriber ledger & admin grant/revoke control table | **Denied** (`service_role` / `conduit_relay_service` only) |
| 17 | `public.monetization_rulesets` | Versioned JSON monetization & placement ruleset overrides | **Denied** (`service_role` / `conduit_relay_service` only) |
| 18 | `public.payment_challenges` | L402 & ContextVM CEP-8 invoices, macaroons, preimages & consumption state | **Denied** (`service_role` / `conduit_relay_service` only) |
| 19 | `public.contextvm_sessions` | Negotiated CEP-8 client `payment_interaction` modes | **Denied** (`service_role` / `conduit_relay_service` only) |
| 20 | `public.brainstorm_search_cache` | Fresh (`expires_at`) + 30-day disaster (`stale_until`) Brainstorm NIP-50 cache | **Denied** (`service_role` / `conduit_relay_service` only) |
| 21 | `public.user_follows` | `kind: 3` follow graph cache for `/api/v1/feeds/following` | **Denied** (`service_role` / `conduit_relay_service` only) |
| 22 | `public.relay_sync_state` | Upstream Brainstorm sync cursors & circuit-breaker state | **Denied** (`service_role` / `conduit_relay_service` only) |

---

## 5. Key PostgreSQL & Supavisor Hardening Notes

1. **Non-Inheritance of `BYPASSRLS`**: PostgreSQL does not inherit `BYPASSRLS` across `GRANT conduit_relay_service TO conduit_relay_app`. Migration `004` & `005` grant explicit `FOR ALL TO service_role, conduit_relay_service` policies disjoint from `anon, authenticated` (avoiding `0006_multiple_permissive_policies` warnings).
2. **`pgx` `QueryExecModeSimpleProtocol` on `:6543`**: Supavisor transaction pooling disables named prepared statements; all `JSONB` parameters are marshaled as UTF-8 `string`s (`marshalJSONStr`) rather than `[]byte` so `pgx` never sends `bytea`.
3. **Advisor Cleanliness**: Always create future migrations with `supabase migration new <name>`, push via `supabase db push --linked`, and verify zero warnings via `supabase db advisors --linked --type all`.
