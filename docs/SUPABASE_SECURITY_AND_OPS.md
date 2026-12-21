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
    PROFILES ||--o| SUBSCRIBER_ENTITLEMENTS : "has current grant"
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
        text policy_status "allowed | flagged | blocked"
    }

    SUBSCRIBER_ENTITLEMENTS {
        bigint id PK
        text pubkey FK "References profiles(pubkey)"
        text tier "Administrative plan label"
        text status "active | paused | revoked | expired"
        integer active_listing_cap
        integer open_market_cap
        integer merchants_per_market_cap
        boolean commercial_hosting_allowed
        text_array entitled_capabilities "User permissions only"
        numeric placement_boost "Ranking multiplier (>= 1.00)"
        text payment_hash FK "References payment_challenges"
        text source "Issuer metadata"
        text external_subscription_id "Opaque account reference"
        timestamptz starts_at
        timestamptz expires_at
    }

    PAYMENT_CHALLENGES {
        text payment_hash PK "SHA256(preimage) 64-hex"
        text macaroon_id UK "Root macaroon identifier"
        text rail "l402 | contextvm_cep8"
        text provider "lnbits | nwc"
        text payer_pubkey FK "Optional bound payer pubkey"
        text capability "subscription_artisan | wot_export | ..."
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

### One current grant per public key

`public.subscriber_entitlements` has a unique `pubkey`. Payment history belongs to `payment_challenges`. A billing reference may be shared across keys. Neither a reference nor the plan label or source confers access. Changing a catalog does not alter grants already issued.

ACE snapshots a direct order after settlement. Conduit Account Management supplies its own values for managed keys. Both trusted writers use `private.replace_grant`, a security-invoker function. Send a complete replacement including the term, caps, permissions, boost and applicable reference. Pass SQL NULL for the unused billing fields. Replacing a grant clears the preceding state, including any previous term. A manager role alone causes no grant write.

`private.active_grants` applies profile policy, active status and `starts_at <= now < expires_at` at read time. With no current grant the relay applies its baseline. Expiry has no effect on the key itself and does not delete or invalidate events. Storage retention is separate.

**Migration review.** Check for duplicate keys before applying the schema. The unique constraint rejects ambiguous input. The migration removes the selection trigger and the three derived profile fields. Review dependent clients before any rollout. Run `supabase/tests/subscription_grants.sql` with `psql -v ON_ERROR_STOP=1` on a disposable, migrated database.

```sql
SELECT pubkey, count(*) FROM public.subscriber_entitlements
GROUP BY pubkey HAVING count(*) > 1;
```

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
| 3 | `public.profiles` | Enriched user/merchant profiles, shopping readiness, WoT score and moderation status | `SELECT` where `policy_status = 'allowed'` |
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
| 16 | `public.subscriber_entitlements` | One current grant per key | **Denied** (`service_role` / `conduit_relay_service` only) |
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
