# ACE Relay — Supabase Installation, Schema, Security Hardening & Operations Guide

## 1. Installing the Schema in Supabase

### Option A: Hosted Supabase Project Deployment (Recommended)
1. Authenticate the Supabase CLI, create or link your project, push all ordered migrations, and seed the predefined Brainstorm categories:
   ```bash
   supabase login
   supabase projects create storm-relay --org-id <YOUR_ORG_ID> --region us-east-1 --db-password '<STRONG_DB_PASSWORD>'
   supabase link --project-ref <YOUR_PROJECT_REF>
   supabase db push --linked
   supabase db query --linked -f supabase/seed.sql
   ```
2. Verify **0 security issues** using Supabase's built-in Security & Performance Advisors:
   ```bash
   supabase db advisors --linked --type security --level info
   ```
3. Create a dedicated least-privilege login role for **ACE Relay** (recommended over connecting as the `postgres` superuser):
   ```sql
   -- Run once via `supabase db query --linked` or the Supabase SQL Editor:
   CREATE ROLE conduit_relay_app WITH LOGIN PASSWORD 'GENERATE_STRONG_RANDOM_PASSWORD';
   GRANT conduit_relay_service TO conduit_relay_app;
   ```
4. Configure `.env` (`chmod 600 .env`) using your **Supavisor Transaction Pooler (`:6543`)** endpoint. Note that Supavisor requires `<role_name>.<project_ref>` in the connection username:
   ```env
   DATABASE_URL="postgres://conduit_relay_app.<YOUR_PROJECT_REF>:PASSWORD@aws-2-us-east-1.pooler.supabase.com:6543/postgres?sslmode=require"
   DB_POOL_MODE="transaction"
   ```

### Option B: Local Development with Supabase CLI & Docker
1. Ensure Docker / OrbStack and Supabase CLI (`v2.81.3+`) are installed:
   ```bash
   supabase start
   supabase db reset
   supabase db advisors
   ```

---

## 2. Migration History & Schema Inventory

Migrations in `supabase/migrations/`:
* **`20261209000001_conduit_core_schema.sql`**: Creates `extensions` (`pgcrypto`, `pg_trgm`), unexposed `private` schema, all 18 `public` tables, GIN / partial / FTS `tsvector` indexes, and `public.v_verified_event_catalog` (`WITH (security_invoker = true)`).
* **`20261209000002_conduit_rls_and_security.sql`**: Enables RLS on all 18 tables, revokes `INSERT/UPDATE/DELETE/TRUNCATE` from `anon` and `authenticated`, creates `conduit_relay_service`, and defines read-only PostgREST `SELECT` policies on public catalog tables.
* **`20261209110721_harden_search_path_and_service_policies.sql`**: Pins `SET search_path = ''` on `private.touch_updated_at()` (`0011_function_search_path_mutable`).
* **`20261209111139_grant_conduit_relay_service_rls_policies.sql`**: Grants `USAGE`/`EXECUTE` on `private` and explicit `FOR ALL TO service_role, conduit_relay_service` RLS policies across all 18 tables.

### Table Summary
| Table / View | Purpose | PostgREST (`anon`/`authenticated`) Policy |
| :--- | :--- | :--- |
| `public.nostr_events` | Raw signed Nostr event store (partial unique indexes for replaceable & addressable kinds) | `SELECT` public kinds only (**blocks `kind: 1059` gift wraps**) |
| `public.event_deletions` | NIP-09 (`kind: 5`) tombstones preventing deleted items from resurrecting | `SELECT` only |
| `public.profiles` | Enriched user & merchant profiles, shopping readiness, WoT score, subscription quota | `SELECT` where `policy_status = 'allowed'` |
| `public.wot_assertions_cache` | Multi-observer NIP-85 (`kind: 30382`) trust assertions cache | `SELECT` only |
| `public.shipping_options` | Open Markets `kind: 30406` shipping & pickup policies | `SELECT` only |
| `public.marketplace_listings` | Updated NIP-99 `kind: 30402` listings, geo-eligibility, readiness & `search_tsv` | `SELECT` active, non-hidden, `allowed` rows |
| `public.calendar_occurrences` | Layer 1 NIP-52 (`31922`, `31923`, `31924`) occurrences & recurring series | `SELECT` active rows |
| `public.event_markets` | Layer 2 (`kind: 30409`) organizer rosters & `direct\|split\|custodial` fee terms | `SELECT` `allowed` rows |
| `public.merchant_booths` | Layer 3 (`kind: 30410`) per-occurrence booths with `terms_hash` & `terms_valid` | `SELECT` `accepted` AND `terms_valid = TRUE` |
| `public.booth_offers` | Per-occurrence SKU quantities & optional event price overrides | `SELECT` only |
| `public.v_verified_event_catalog` | `security_invoker = true` 3-layer verified event catalog view | Inherits underlying table RLS |
| `public.category_feeds` | Predefined Brainstorm category searches warmed by background preloader | `SELECT` active categories |
| `public.entity_tags` | NIP-32 (`kind: 1985`) store & product tags relayed to Brainstorm | `SELECT` only |
| `public.social_signals` | Aggregated reactions (`7`), comments (`1111`), and zaps (`9735`) | `SELECT` only |
| `public.brainstorm_search_cache` | Fresh (`expires_at`) + 30-day disaster (`stale_until`) Brainstorm NIP-50 cache | **Denied** (`service_role` / `conduit_relay_service` only) |
| `public.user_follows` | `kind: 3` follow graph cache for `/api/v1/feeds/following` | **Denied** (`service_role` / `conduit_relay_service` only) |
| `public.relay_sync_state` | Upstream Brainstorm sync cursors & circuit-breaker state | **Denied** (`service_role` / `conduit_relay_service` only) |
| `public.payment_challenges` | L402 & ContextVM CEP-8 invoices, macaroons, preimages & consumption state | **Denied** (`service_role` / `conduit_relay_service` only) |
| `public.contextvm_sessions` | Negotiated CEP-8 client `payment_interaction` modes | **Denied** (`service_role` / `conduit_relay_service` only) |

---

## 3. Critical PostgreSQL & Supavisor Lessons Applied

1. **Non-Inheritance of `BYPASSRLS` in PostgreSQL**:
   * PostgreSQL does **not** inherit the `BYPASSRLS` attribute across `GRANT conduit_relay_service TO conduit_relay_app`, and Hosted Supabase's SQL Editor does not permit non-superusers to grant `BYPASSRLS`. Explicit `FOR ALL TO service_role, conduit_relay_service` RLS policies solve this cleanly while keeping role sets disjoint from `anon, authenticated` (preventing `0006_multiple_permissive_policies` advisor warnings).
2. **`pgx` `QueryExecModeSimpleProtocol` & `JSONB` Columns on `:6543`**:
   * Supavisor transaction pooling (`:6543`) requires disabling named prepared statements (`pgx.QueryExecModeSimpleProtocol`). In SimpleProtocol mode, `pgx/v5` encodes Go `[]byte` values as PostgreSQL `bytea` (`\x...`) rather than JSON text; ACE Relay therefore marshals all `JSONB` parameters as UTF-8 `string`s (`marshalJSONStr`).
3. **Zero Private Data Leakage via Data API**:
   * Verified via live E2E penetration checks in `internal/e2e_supabase_test.go`: querying `/rest/v1/nostr_events?kind=eq.1059` or `/rest/v1/payment_challenges` with a public `sb_publishable_...` / `anon` key returns `0` rows.
4. **Creating Future Schema Changes**:
   * Always scaffold new migrations with `supabase migration new <name>`, push with `supabase db push --linked`, and verify with `supabase db advisors --linked --type all`.
