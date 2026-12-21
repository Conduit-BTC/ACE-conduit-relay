# ACE Relay — Agentic Commerce Engine Relay

**ACE Relay** (**Agentic Commerce Engine Relay**) is a unified Go Nostr marketplace relay, trust-ranked feed engine, and autonomous agent commerce server built on **Khatru** (`fiatjaf.com/nostr/khatru`) and **Supabase (PostgreSQL 17)**.

---

## 1–3. Architecture, Boundaries & Schema Summary

* **Architecture & Brainstorm Resilience**: Ingests NIP-85 (`30382`) Web of Trust assertions and NIP-32 (`1985`) store tags from Brainstorm, reconciles Updated NIP-99 / Open Markets listings (`30402`, `30406`) and PR #15 Three-Layer Event Markets (`31922/31923/31924` + `30409` + `30410` `terms_hash`), and guarantees uptime via a 4-tier fallback (`cache_fresh` → `brainstorm_live` → `cache_stale_fallback` → `postgres_local_fallback`).
* **Strict Client vs. Relay Separation**: Buyer, Merchant/Organizer, and Autonomous AI Agent key custody, signing (NIP-07 / NIP-46 / NIP-98 / NIP-42), and live checkout verification stay client-side; ACE Relay handles WoT filtering, shopping-readiness ranking, NIP-59 (`kind: 1059`) gift-wrap inbox protection, and **L402** + **ContextVM (CEP-6 / CEP-8)** Lightning monetization (`LNBits` or `NWC`).
* **Supabase Schema & JSON Monetization Ruleset**: Backed by 21 RLS-protected PostgreSQL tables (`subscriber_entitlements`, `payment_challenges`, `paid_placements`, `monetization_rulesets`, catalog & cache tables) and a hot-reloadable JSON policy (`config/monetization_rules.json`) so paid feeds, field redactions, subscriber entitlements, and WoT-guarded product placement can be configured without code changes.

### Documentation Index (`docs/`)
* **[Architecture & Data Flow Diagrams](./docs/ARCHITECTURE_AND_DATA_FLOWS.md)** — Expanded repository layout, client/relay separation matrix, and Mermaid diagrams for Brainstorm sync, Event Markets `terms_hash`, and L402 / ContextVM flows.
* **[JSON Monetization, Paid Feeds & Placement Rules](./docs/MONETIZATION_AND_PLACEMENT_RULES.md)** — Configuring `config/monetization_rules.json` and Supabase overrides for subscriber tiers, paid/freemium feeds, field redaction, and product placement.
* **[Supabase Schema, Subscriber Controls & Security Ops](./docs/SUPABASE_SECURITY_AND_OPS.md)** — Full 21-table schema inventory, subscriber entitlement ER & RLS diagrams, admin SQL controls, and Supavisor `:6543` hardening.
* **[REST API, WebSocket, L402 & ContextVM Spec](./docs/API_AND_WEBSOCKET_SPEC.md)** — Full endpoint/protocol specification, `.env` NIP-42 & NIP-98 switches, and architectural gap notes.

---

## 4. Installation, Supabase Hardening & Running ACE Relay

### Step 1: Provision & Migrate Supabase

**Hosted Supabase (Recommended)**:
```bash
# Authenticate and create or link your Supabase project
supabase login
supabase link --project-ref <YOUR_PROJECT_REF>

# Push all 6 ordered SQL migrations and seed predefined Brainstorm category feeds
supabase db push --linked
supabase db query --linked -f supabase/seed.sql

# Verify 0 security issues with Supabase Advisors
supabase db advisors --linked --type security --level info
```

Create a least-privilege login role for ACE Relay (instead of running with the `postgres` superuser):
```sql
CREATE ROLE conduit_relay_app WITH LOGIN PASSWORD 'STRONG_RANDOM_PASSWORD';
GRANT conduit_relay_service TO conduit_relay_app;
```

*(For local Docker development, run `supabase start && supabase db reset && supabase db advisors`.)*

### Step 2: Configure `.env` & `config/monetization_rules.json`

```bash
cp .env.example .env
chmod 600 .env
```

Set the required fields in `.env`:
* `DATABASE_URL`: Use your Supabase **Transaction Pooler (`:6543`)** URL with the `<role>.<project_ref>` username format:
  `postgres://conduit_relay_app.<YOUR_PROJECT_REF>:<PASSWORD>@aws-2-us-east-1.pooler.supabase.com:6543/postgres?sslmode=require`
* `DB_POOL_MODE="transaction"` (automatically enables `pgx.QueryExecModeSimpleProtocol`)
* `RELAY_PRIVKEY` & `RELAY_PUBKEY`: 64-char hex Nostr keypair for NIP-11 identity and signing ContextVM `11316/11317/25910` events
* `CONDUIT_ROOT_OBSERVER_PUBKEY`: Conduit's dedicated Brainstorm ROOT WoT observer pubkey
* `NIP42_AUTH_ENABLED` & `NIP42_AUTH_MODE`: WebSocket **NIP-42** authentication toggle (`true`/`false`) and mode (`"giftwrap"` default | `"writes"` | `"all"`)
* `NIP98_AUTH_ENABLED`, `NIP98_PROTECT_ALL_REST` & `NIP98_REQUIRE_ON_UPGRADE`: HTTP REST **NIP-98** (`kind: 27235`) toggles (`true`/`false`), supporting both `Authorization: Nostr <base64>` and `X-Nostr-Auth: Nostr <base64>` alongside `Authorization: L402 ...`
* `L402_SECRET_KEY`: `openssl rand -hex 32` (weak or placeholder secrets are rejected at startup)
* `MONETIZATION_RULES_PATH`: Defaults to `config/monetization_rules.json` (with optional live DB override from `public.monetization_rulesets`)
* `LIGHTNING_PROVIDER`:
  * `"lnbits"` → set `LNBITS_URL`, `LNBITS_INVOICE_KEY`, `LNBITS_WEBHOOK_SECRET`
  * `"nwc"` → set `NWC_URI="nostr+walletconnect://..."` (with `make_invoice` and `lookup_invoice` permissions)

### Step 3: Test, Build & Run

```bash
# Static analysis + unit & race tests
make vet
make test

# Full live E2E test suite against linked Supabase + wss://search.brainstorm.world
CONDUIT_LIVE_SUPABASE_TEST=1 \
CONDUIT_SUPABASE_REST_URL="https://<YOUR_PROJECT_REF>.supabase.co/rest/v1" \
CONDUIT_SUPABASE_PUBLISHABLE_KEY="<YOUR_SB_PUBLISHABLE_KEY>" \
go test -v -race ./...

# Run locally on :3334 (WebSocket + NIP-11 at /, REST API at /api/v1/*)
make run

# Or build & run production container
docker build -t ace-relay .
docker run --rm -p 3334:3334 --env-file .env ace-relay
```

---

## 5. REST API Quick Summary (`/api/v1`)

| Method & Path | Auth / Gate | Purpose |
| :--- | :--- | :--- |
| `GET /api/v1/health` | App Gate | Supabase, Lightning rail, NIP-42/98 flags, ContextVM, and Brainstorm breaker health |
| `GET /api/v1/feeds/favorites` | Ruleset (`public`) | Weighted-random (`-LN(RANDOM())/weight`) featured products, merchants, and events |
| `GET /api/v1/feeds/search` | Ruleset (`public`) | Scoped search (`scope=all\|products\|merchants\|events\|event_catalog`, `q`, `category`, `merchant_pubkey`, `market`, `country`, `observer`) |
| `GET /api/v1/feeds/categories` | App Gate | Lists predefined Brainstorm category feeds and preload timestamps |
| `GET /api/v1/feeds/categories/{slug}` | App Gate | Returns preloaded/cached category listings filtered by shopper country & readiness |
| `GET /api/v1/feeds/events` | App Gate | Event Markets discovery (`active` first, then `upcoming` by `start_ts ASC`, optional `include_ended`) |
| `GET /api/v1/feeds/events/{marketRef}/catalog` | App Gate | Verified 3-layer event catalog (`30409` + `31922/31923` + `30410` `terms_hash` + `30402`) |
| `GET /api/v1/feeds/following` | App Gate / NIP-98 | Chronological listings from merchants followed (`kind: 3`) by `?pubkey=` or NIP-98 `me` |
| `GET /api/v1/feeds/custom/{feedKey}` | **JSON Ruleset** | Dynamically serves any custom paid/subscriber/freemium feed in `monetization_rules.json` |
| `GET /api/v1/merchants/{pubkey}` | App Gate | Enriched merchant profile supporting sparse fieldsets (`?fields=shipping,payment`) |
| `POST /api/v1/merchants/{pubkey}/tags` | Signed `1985` | Stores user-signed NIP-32 store tag and relays upstream to `BRAINSTORM_TAG_RELAYS` |
| `GET /api/v1/merchant/me/telemetry` | **NIP-98** (`27235`) | Subscription quota, itemized shopping-readiness checklist, and WoT visibility status |
| `GET /api/v1/payments/discovery` | Public | Advertises L402 pricing, active ruleset metadata, tiers, and ContextVM MCP tools |
| `GET /api/v1/payments/ruleset` | Public | Returns the active JSON monetization, delivery, and placement ruleset |
| `POST /api/v1/subscriptions/upgrade` | L402 + target key NIP-98 on redemption | Mints Macaroon + BOLT11 (`LNBits`/`NWC`); replaces the effective grant for one key |
| `POST /api/v1/placements/boost` | **JSON Ruleset / L402** | Purchases WoT-guarded promoted placement slot (inert while `promoted_slots.enabled=false`) |
| `GET /api/v1/payments/status/{paymentHash}` | App Gate | Polls Supabase + live `LNBits` / `NWC` `LookupInvoice` settlement |
| `POST /api/v1/webhooks/lnbits` | Webhook Secret | Cryptographically verified LNBits settlement callback (`X-Webhook-Secret`) |
| `GET /api/v1/pro/wot/export` | **Subscriber or L402** | Free via NIP-98 for active `pro`/`enterprise` subscribers; per-call L402 otherwise |
| `GET /api/v1/pro/feeds/firehose` | **Subscriber or L402** | Free via NIP-98 for active `pro`/`enterprise` subscribers; per-call L402 otherwise |

---

## License & Community

* **License**: [MIT License](./LICENSE) — Copyright (c) 2026 Conduit-BTC contributors. (`Conduit` names, logos, and marks remain reserved.)
* **Code of Conduct**: [CODE_OF_CONDUCT.md](./CODE_OF_CONDUCT.md) — Enforcement & security contact: `contact@conduitbtc.com`.
