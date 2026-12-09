# Supabase Installation, Security Hardening & Operations Guide

## 1. Installing the Schema in Supabase

### Option A: Local Development with Supabase CLI
1. Ensure Docker Desktop and Supabase CLI (`v2.79+`) are installed:
   ```bash
   supabase --version
   ```
2. From `/Users/bk/github/conduit/newrelay`, start the local Supabase stack and apply migrations + seed categories:
   ```bash
   supabase start
   supabase db reset
   ```
3. Run Supabase's built-in security & performance advisors to verify zero exposed-RLS or view-bypass findings:
   ```bash
   supabase db advisors
   ```

### Option B: Hosted Supabase Project Deployment
1. Link your project and push the two ordered SQL migrations + seed data:
   ```bash
   supabase login
   supabase link --project-ref <YOUR_PROJECT_REF>
   supabase db push
   psql "$DIRECT_POSTGRES_URL" -f supabase/seed.sql
   ```
2. Create a dedicated least-privilege login role for the Go relay (recommended over using the `postgres` superuser):
   ```sql
   -- Run once in the Supabase SQL Editor:
   CREATE ROLE conduit_relay_app WITH LOGIN PASSWORD 'GENERATE_STRONG_RANDOM_PASSWORD';
   GRANT conduit_relay_service TO conduit_relay_app;
   ```
3. Copy your **Transaction Pooler (`:6543`)** connection string from **Project Settings → Database → Connection string**, replace `postgres.<PROJECT_REF>` with `conduit_relay_app.<PROJECT_REF>`, and set it in `.env`:
   ```env
   DATABASE_URL="postgres://conduit_relay_app.<YOUR_PROJECT_REF>:PASSWORD@aws-2-us-east-1.pooler.supabase.com:6543/postgres?sslmode=require"
   DB_POOL_MODE="transaction"
   ```

---

## 2. Supabase Security Checklist Applied in This Implementation

1. **Row-Level Security (RLS) Enabled on Every `public` Table**:
   * All 18 tables in `public` run `ALTER TABLE ... ENABLE ROW LEVEL SECURITY` in `20261209000002_conduit_rls_and_security.sql`.
2. **Zero Gift-Wrap (`kind: 1059`) or Payment Leakage via Supabase Data API**:
   * `anon` and `authenticated` roles have `INSERT`, `UPDATE`, `DELETE`, and `TRUNCATE` explicitly revoked across `public`.
   * `public.nostr_events` RLS policy strictly allowlists public event kinds (`0`, `3`, `5`, `7`, `1111`, `1985`, `9735`, `10002`, `10050`, `10063`, `11316`, `11317`, `30382`, `30402`, `30405`, `30406`, `30409`, `30410`, `31922..31925`). Private NIP-59 gift wraps (`kind: 1059`), seals (`13`), and rumors (`14/16/17`) are **never** selectable through PostgREST; they can only be read over Khatru WebSocket after cryptographic NIP-42 `AUTH` as the `#p` recipient.
   * `payment_challenges`, `contextvm_sessions`, `brainstorm_search_cache`, `user_follows`, and `relay_sync_state` have **no** `anon`/`authenticated` policies (100% default-deny via PostgREST).
3. **Views Use `security_invoker = true`**:
   * `public.v_verified_event_catalog` is created with `WITH (security_invoker = true)` (PostgreSQL 15+), preventing views from bypassing underlying table RLS policies.
4. **No `SECURITY DEFINER` Functions in Exposed Schemas**:
   * Trigger helpers (`private.touch_updated_at()`) reside inside the unexposed `private` schema with `REVOKE ALL ON SCHEMA private FROM PUBLIC, anon, authenticated`.
5. **Supavisor Transaction Pooler Safety (`:6543`)**:
   * `internal/db/pool.go` automatically switches `pgx` to `pgx.QueryExecModeSimpleProtocol` whenever port `:6543` or `DB_POOL_MODE=transaction` is used, eliminating prepared-statement collisions across pooled connections.
6. **Secret Hygiene**:
   * Never expose `DATABASE_URL`, `SUPABASE_SERVICE_ROLE_KEY`, `RELAY_PRIVKEY`, `LNBITS_INVOICE_KEY`, `NWC_URI`, or `L402_SECRET_KEY` to browser bundles. Keep `.env` chmod `600` in production or inject via Fly.io / Railway / Vault secrets.
