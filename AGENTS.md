# AGENTS.md — Conduit New Relay (`newrelay`)

## Build & Verification Commands
- **Compile all packages**: `go build ./...`
- **Static analysis**: `go vet ./...`
- **Unit & race tests**: `go test -v -race ./...`
- **Live Supabase + Brainstorm E2E suite**: `CONDUIT_LIVE_SUPABASE_TEST=1 go test -v -race ./internal -run TestLiveSupabaseFullStack`
- **Build binary**: `make build` (outputs `bin/conduit-relay`)

## Supabase Workflow
- Linked test project: `storm-relay` (`noqtcbfkvhfqohbzoobx` in org `Conduit Relays` `zgnklvnelwmzsstfrvxx`).
- Migrations live in `supabase/migrations/` and seed categories in `supabase/seed.sql`. Always create new migrations via `supabase migration new <name>` and run `supabase db advisors --linked` after DDL changes.
- Every table in `public` MUST enable Row-Level Security (`ENABLE ROW LEVEL SECURITY`) and grant `FOR ALL TO service_role, conduit_relay_service` (since PostgreSQL does not inherit `BYPASSRLS` across `GRANT role TO user`).
- Views in `public` MUST set `WITH (security_invoker = true)`.
- Internal trigger/helper functions MUST live in the unexposed `private` schema with `SET search_path = ''` (never `SECURITY DEFINER` in `public`).
- When connecting to Supabase Supavisor transaction pooler (`:6543`), keep `DB_POOL_MODE="transaction"` so `pgx` uses `QueryExecModeSimpleProtocol`, and pass JSONB parameters as `string` (never `[]byte`, which `pgx` SimpleProtocol encodes as `bytea`).

## Architectural Guardrails
- Custom Domain & Subdomain Resolution Middleware is intentionally out of scope — do not add host-header storefront routing middleware.
- Feed responses are display snapshots (`non_reservable_display_only: true`); client apps remain responsible for live authority checks and NIP-07/NIP-46 signing.
- Never allow unauthenticated reads or broadcasts of `kind: 1059` NIP-59 gift wraps (`NIP42_GIFTWRAP_MODE="enforce"`).
