# ACE Relay — Agentic Commerce Engine Relay

**ACE Relay** (**Agentic Commerce Engine Relay**) is a unified Go Nostr marketplace relay, feed engine, and autonomous agent commerce server built on **Khatru** (`fiatjaf.com/nostr/khatru`) and **Supabase (PostgreSQL 17)**.

It reconciles **Brainstorm** NIP-50 / NIP-85 Web of Trust intelligence with **Updated NIP-99 / Open Markets** product catalogs (`30402`, `30405`, `30406`) and the **PR #15 Three-Layer Event Markets Redesign** (`31922/31923/31924` + `30409` + `30410`), while exposing a unified **L402** + **ContextVM (CEP-6 / CEP-8 MCP over Nostr)** Lightning payment rail backed by **LNBits** or **NWC (NIP-47)**.

---

## 1. Repository Layout

* `cmd/conduit-relay/main.go` — Server entrypoint mounting Khatru WebSocket + NIP-11 at `/` and Chi REST API at `/api/v1/*`
* `internal/config/config.go` & `.env.example` — Environment configuration (`LNBits` / `NWC`, Brainstorm relays, WoT gates, L402, ContextVM)
* `internal/db/pool.go` — Supabase Supavisor (`:6543` transaction pooler) connection pool (`QueryExecModeSimpleProtocol`)
* `internal/domain/` — Parsers, shopping-readiness scoring, and deterministic `ComputeEventTermsHash` (`SHA256`) for `30402`, `30406`, `30409`, `30410`, `31922/31923/31924`, and `30382`
* `internal/brainstorm/` — Upstream Brainstorm NIP-50 / NIP-85 background sync, intersection reconciliation, circuit breaker, category preloader, and 4-tier offline resilience cache
* `internal/relay/` — Khatru policies (`OnEvent`, NIP-42 `AUTH` gift-wrap inbox protection, `PreventBroadcast`, NIP-50 WebSocket search) and PostgreSQL event store
* `internal/auth/` & `internal/security/` — Configurable **NIP-98** HTTP Auth (`NIP98_AUTH_ENABLED`, single-use replay guard, SHA-256 `payload` body integrity, `X-Nostr-Auth` co-existence with L402), trusted-proxy CIDR IP extraction, per-IP token-bucket rate limiters, NIP-13 PoW verifier, and security headers
* `internal/httpapi/` — REST feed & telemetry router (`/api/v1/*`) and shopper geo-IP location resolver
* `internal/payments/` — Pluggable `LNBits` + `NWC` (`NIP-47` NIP-44/NIP-04, wallet signature verification) Lightning backend and hardened single-use L402 Macaroon middleware (`capability` + `amount_sats` + `expires_at` + `pubkey` caveats, invoice-mint rate limiting, pending-invoice reuse/caps)
* `internal/contextvm/` — ContextVM `CEP-6` discovery (`11316`, `11317`) and `CEP-8` paid MCP JSON-RPC over Nostr (`25910` NIP-44 v2 encrypted, anti-replay, bounded transparent-payment watchers)
* `internal/e2e_supabase_test.go` — Live end-to-end test suite against hosted Supabase + `wss://search.brainstorm.world`
* `supabase/migrations/` & `supabase/seed.sql` — Ordered PostgreSQL migrations, strict Row-Level Security (RLS), `security_invoker` views, and predefined category seeds
* `docs/API_AND_WEBSOCKET_SPEC.md` — Complete REST, WebSocket, L402, ContextVM, and Architectural Gaps specification
* `docs/SUPABASE_SECURITY_AND_OPS.md` — Complete Supabase installation, RLS security hardening, table schema reference, and operations guide

---

## 2. Unified Separation of Concerns (Frontend Apps vs. ACE Relay)

ACE Relay ships as a **single unified release** (supporting Conduit's `CONDUIT_ROOT_OBSERVER_PUBKEY` default perspective alongside custom `?observer=<hex>` / `observer:me` perspectives, social signals, L402, and ContextVM from day one). Custom Domain & Subdomain Resolution Middleware is intentionally excluded.

| Layer | Strict Responsibility Boundary |
| :--- | :--- |
| **Buyer Frontend App** | • **Non-custodial signing**: NIP-07, NIP-46, or ephemeral guest key (private keys never touch ACE Relay).<br>• **Display vs. Checkout Authority**: Treats `/api/v1/feeds/*` responses as `non_reservable_display_only: true` snapshots; performs a live WebSocket `REQ` (`30402`, `30406`, `30410`, `5`) before cart commit/payment.<br>• **Private Order Construction**: Builds NIP-17/59 (`kind: 1059`) encrypted `kind: 16` orders pinning `booth_30410_event_id` and settles directly with merchants.<br>• **Location Context**: Passes `?country=` / `X-Shopper-Country` (or lets Cloudflare `CF-IPCountry` resolve automatically). |
| **Merchant / Organizer Frontend App** | • **Event Authoring & Signing**: Locally signs `kind: 0` (profile + policies + hours + `linked_social_pubkey`), `kind: 30402` (static shop catalog), `kind: 30406` (shipping/pickup options), `kind: 30409` (event market roster + `direct\|split\|custodial` fee terms), and `kind: 30410` (per-occurrence booth with `terms_hash`).<br>• **Contention-Free Event Sales**: Decrements flash-sale/livestream inventory by re-signing `kind: 30410` only — leaving `kind: 30402` untouched.<br>• **Upgrades & Telemetry**: Signs NIP-98 (`kind: 27235`) for `/api/v1/merchant/me/telemetry` and pays L402 BOLT11 challenges via WebLN/NWC. |
| **Autonomous AI Agents** | • **Discovery**: Discovers ACE Relay tools and satoshi pricing via Nostr `kind: 11316` & `11317` (ContextVM CEP-6) or `GET /api/v1/payments/discovery`.<br>• **Execution & Settlement**: Invokes tools over WebSocket `kind: 25910` (CEP-8 `explicit_gating`, `transparent`, or `direct_payment` L402) or HTTP L402 endpoints. |
| **ACE Khatru WebSocket (`wss://`)** | • **Protocol**: NIP-01, NIP-09, NIP-11, NIP-42 `AUTH`, NIP-45 `COUNT`, NIP-50 `search`, NIP-59 gift-wrap protection.<br>• **Recipient Privacy**: Enforces NIP-42 `AUTH` matching `#p` on both stored `REQ`/`COUNT` and live `PreventBroadcast` for `kind: 1059`.<br>• **Write Gates**: Enforces `MIN_PUBLISH_WOT_SCORE`, moderation status, strict `30402/30406/30409/30410` schema validation, and subscription `active_listing_cap`. |
| **ACE REST API (`/api/v1/*`)** | • **Shared Foundation**: Excludes blocked/low-WoT actors, ranks unilateral-checkout-ready items first (`merchant_shopping_ready AND product_shopping_ready`), and filters physical items by shopper `shippable_countries`.<br>• **4-Tier Brainstorm Resilience**: `cache_fresh` → `brainstorm_live` (reconciles `0`, `30402`, `30409` into Supabase) → `cache_stale_fallback` (30-day retention if Brainstorm disappears) → `postgres_local_fallback` (`tsvector` + cached `wot_score`). |

---

## 3. Supabase Schema Overview (18 RLS-Protected Tables + Verified Catalog View)

1. **`public.nostr_events` & `public.event_deletions`**: Raw signed event store with partial unique indexes for NIP-01 replaceable (`0, 3, 10000..19999`) and addressable (`30000..39999`) winners, GIN index on `tag_values`, and NIP-09 (`kind: 5`) deletion tombstones so pruned products/booths never resurrect during Brainstorm reconciliation.
2. **`public.profiles` & `public.wot_assertions_cache`**: Merged `kind: 0` + store policies (`return_policy`, `cancellation_policy`, `fulfillment_terms`), `opening_hours` JSONB, `linked_social_pubkey`, `brainstorm_tags`, `service_areas`, cached Brainstorm `wot_score` / `wot_rank`, generated `merchant_shopping_ready`, subscription tier (`free|pro|enterprise`), `active_listing_cap`, and `search_tsv`.
3. **`public.shipping_options` (`30406`) & `public.marketplace_listings` (`30402`)**: Open Markets classification (`simple|variable|variation`, `digital|physical`, `parent_coordinate`, `shipping_option_refs`), denormalized GIN-indexed `shippable_countries` for single-scan shopper geo-filtering, generated `product_shopping_ready`, and `search_tsv`.
4. **PR #15 Three-Layer Event Markets Redesign**:
   * `public.calendar_occurrences` (`31922`, `31923`, `31924`)
   * `public.event_markets` (`30409`: `open|closed`, `direct|split|custodial` collection mode, `rate_bps`, `admitted_pubkeys`)
   * `public.merchant_booths` (`30410`: verified automatically via `terms_hash = SHA256([start, end, location, collection_mode, collection_policy, rate_bps])` whenever any layer changes)
   * `public.booth_offers` (per-occurrence SKU quantities & optional price overrides)
   * `public.v_verified_event_catalog` (`WITH (security_invoker = true)` view joining all 3 layers + `30402` + `profiles`)
5. **Resilience, Categories, Tags & Payments**:
   * `public.brainstorm_search_cache` (`expires_at` fresh window + `stale_until` 30-day disaster retention for product coordinates and user/merchant `matched_pubkeys`)
   * `public.category_feeds`, `public.entity_tags` (`1985`), `public.user_follows` (`3`), `public.social_signals` (`7/1111/9735`), `public.relay_sync_state`
   * `public.payment_challenges` & `public.contextvm_sessions` (unified L402 Macaroon + ContextVM CEP-8 ledger)

---

## 4. Installation, Supabase Hardening & Running ACE Relay

### Step 1: Provision & Migrate Supabase

**Hosted Supabase (Recommended / Tested on `storm-relay`)**:
```bash
# Authenticate and create or link your Supabase project
supabase login
supabase link --project-ref <YOUR_PROJECT_REF>

# Push all 4 ordered SQL migrations and seed predefined Brainstorm category feeds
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

### Step 2: Configure `.env`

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
* `NIP42_AUTH_ENABLED` & `NIP42_AUTH_MODE`: WebSocket **NIP-42** authentication toggle (`true`/`false`) and mode (`"giftwrap"` default | `"writes"` | `"all"`).
* `NIP98_AUTH_ENABLED`, `NIP98_PROTECT_ALL_REST` & `NIP98_REQUIRE_ON_UPGRADE`: HTTP REST **NIP-98** (`kind: 27235`) authentication toggles (`true`/`false`), supporting both `Authorization: Nostr <base64>` and `X-Nostr-Auth: Nostr <base64>` alongside `Authorization: L402 ...`.
* `L402_SECRET_KEY`: `openssl rand -hex 32` (weak or placeholder secrets are automatically rejected at startup).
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
| `GET /api/v1/health` | App Gate | Supabase, Lightning rail, ContextVM, and Brainstorm circuit-breaker health |
| `GET /api/v1/feeds/favorites` | App Gate | Weighted-random (`-LN(RANDOM())/weight`) featured products, merchants, and events |
| `GET /api/v1/feeds/search` | App Gate | Scoped search (`scope=all\|products\|merchants\|events\|event_catalog`, `q`, `category`, `merchant_pubkey`, `market`, `country`, `observer`) |
| `GET /api/v1/feeds/categories` | App Gate | Lists predefined Brainstorm category feeds and preload timestamps |
| `GET /api/v1/feeds/categories/{slug}` | App Gate | Returns preloaded/cached category listings filtered by shopper country & readiness |
| `GET /api/v1/feeds/events` | App Gate | Event Markets discovery (`active` first, then `upcoming` by `start_ts ASC`, optional `include_ended`) |
| `GET /api/v1/feeds/events/{marketRef}/catalog` | App Gate | Verified 3-layer event catalog (`30409` + `31922/31923` + `30410` `terms_hash` + `30402`) |
| `GET /api/v1/feeds/following` | App Gate | Chronological listings from merchants followed (`kind: 3`) by `?pubkey=` |
| `GET /api/v1/merchants/{pubkey}` | App Gate | Enriched merchant profile supporting sparse fieldsets (`?fields=shipping,payment`) |
| `POST /api/v1/merchants/{pubkey}/tags` | Signed `1985` | Stores user-signed NIP-32 store tag and relays upstream to `BRAINSTORM_TAG_RELAYS` |
| `GET /api/v1/merchant/me/telemetry` | **NIP-98** (`27235`) | Subscription quota, itemized shopping-readiness checklist, and WoT visibility status |
| `GET /api/v1/payments/discovery` | Public | Advertises L402 pricing + ContextVM pubkey, relays, PMIs, and MCP tool schemas |
| `POST /api/v1/subscriptions/upgrade` | **L402** (`402`) | Mints Macaroon + BOLT11 (`LNBits` or `NWC`); upgrades merchant to `pro` upon `<mac>:<preimage>` |
| `GET /api/v1/payments/status/{paymentHash}` | App Gate | Polls Supabase + live `LNBits` / `NWC` `LookupInvoice` settlement |
| `POST /api/v1/webhooks/lnbits` | Webhook Secret | Instant LNBits settlement callback (`X-Webhook-Secret`) |
| `GET /api/v1/pro/wot/export` | **L402** (`402`) | Paid per-call bulk export of reconciled merchant WoT & readiness scores |
| `GET /api/v1/pro/feeds/firehose` | **L402** (`402`) | Paid per-call firehose feed for external indexers and autonomous AI agents |

See **`docs/API_AND_WEBSOCKET_SPEC.md`** for full protocol payloads and architectural gap notes, and **`docs/SUPABASE_SECURITY_AND_OPS.md`** for full database hardening and operational runbooks.

---

## 6. License & Community

* **License**: [MIT License](./LICENSE) — Copyright (c) 2026 Conduit-BTC contributors. (`Conduit` names, logos, and marks remain reserved.)
* **Code of Conduct**: [CODE_OF_CONDUCT.md](./CODE_OF_CONDUCT.md) — Enforcement & security contact: `contact@conduitbtc.com`.
