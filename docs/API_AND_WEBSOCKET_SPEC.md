# Conduit Marketplace Relay — REST API, WebSocket, L402 & ContextVM Specification

## 1. Strict Separation of Concerns: Frontend Apps vs. Relay Backend

Conduit implements a **single unified release** where key custody, cryptographic signing, and live checkout verification stay strictly in the client applications, while trust-ranked discovery, Brainstorm reconciliation, offline resilience caching, and Lightning API gating live in the Go Khatru relay.

| Surface | Owns (Client-Side) | Consumes on Relay (Server-Side) |
| :--- | :--- | :--- |
| **Buyer App (`apps/market`)** | • NIP-07 / NIP-46 / ephemeral guest signing<br>• **Live checkout authority check**: Feed results are marked `non_reservable_display_only: true` — adding to cart / paying fetches live `30402`/`30406`/`30410` + `kind:5` deletion checks directly over WebSocket<br>• NIP-17 / NIP-59 (`kind: 1059`) encrypted `kind: 16` order & `kind: 17` receipt construction (pinning `booth_30410_event_id`)<br>• Shopper country/region selector (`?country=` or `X-Shopper-Country`)<br>• Paying merchant Lightning / Spark / Cashu invoices directly (non-custodial) | • `GET /api/v1/feeds/favorites`<br>• `GET /api/v1/feeds/search`<br>• `GET /api/v1/feeds/categories` & `/{slug}`<br>• `GET /api/v1/feeds/events` & `/{marketRef}/catalog`<br>• `GET /api/v1/merchants/{pubkey}?fields=shipping,payment`<br>• `POST /api/v1/merchants/{pubkey}/tags` (`kind: 1985`)<br>• `wss://relay` (`REQ` with NIP-42 `AUTH` for `kind: 1059` inbox) |
| **Merchant & Organizer App (`apps/merchant`)** | • Local construction & signing of `kind: 0` (profile + policies + hours), `kind: 30402` (static product catalog), `kind: 30406` (shipping/pickup options), `kind: 30409` (event market roster), `kind: 30410` (per-occurrence booth & SKU stock with `terms_hash`), and `kind: 5` deletions<br>• Post-sale booth stock decrements by re-signing `kind: 30410` only (leaving `30402` untouched)<br>• NIP-98 (`kind: 27235`) HTTP Auth signing for private telemetry<br>• Paying L402 / ContextVM Lightning challenges via WebLN / NWC | • `wss://relay` (`EVENT` publish gated by WoT & tier cap)<br>• `GET /api/v1/merchant/me/telemetry` (NIP-98)<br>• `POST /api/v1/subscriptions/upgrade` (L402)<br>• `GET /api/v1/payments/status/{paymentHash}` |
| **AI Agents & External Consumers** | • Discovering Conduit via Nostr `kind: 11316` & `11317` (ContextVM CEP-6)<br>• Paying Lightning challenges via L402 HTTP headers or ContextVM CEP-8 (`explicit_gating` or `transparent` over `kind: 25910`) | • `wss://relay` (`kind: 25910` NIP-44 encrypted MCP JSON-RPC)<br>• `GET /api/v1/payments/discovery`<br>• `GET /api/v1/pro/wot/export` (L402)<br>• `GET /api/v1/pro/feeds/firehose` (L402) |

*(Note: Custom Domain & Subdomain Resolution Middleware is intentionally excluded.)*

---

## 2. Shared Foundation Rules Applied Across All Feeds

1. **Conduit ROOT Perspective (`CONDUIT_ROOT_OBSERVER_PUBKEY`)**: All Brainstorm NIP-50 searches default to `observer:<CONDUIT_ROOT_OBSERVER_PUBKEY> sort:rank` (recalculated every ~2 hours upstream), while accepting an explicit `?observer=<64-hex>` parameter (or `observer:me` after NIP-42 AUTH on WebSocket) without requiring a second release.
2. **Moderation & WoT Floor**: Automatically excludes `policy_status = 'blocked'` records and authors below `MIN_DISCOVER_WOT_SCORE`.
3. **Shopping Readiness Prioritization**:
   * **Merchant Ready (`merchant_shopping_ready`)**: Complete `kind: 0` (`name`/`display_name` + `about` + `picture`) AND valid `lud16` AND at least one published `kind: 30406` shipping/pickup policy.
   * **Product Ready (`product_shopping_ready`)**: At least one image + valid variant parent link + valid price + (`digital` format OR (`weight`/`dim` + `shipping_option`/pickup location)).
   * Unilateral-checkout-ready items (`merchant_shopping_ready AND product_shopping_ready`) sort above unready items, while keeping unready merchants discoverable below.
4. **Shopper Location Eligibility**: Extracted in priority order from `?country=US&region=US-TX` → `X-Shopper-Country` header → `CF-IPCountry` / `X-Vercel-IP-Country` edge IP header. Excludes physical listings whose resolved `30406` `shippable_countries` exclude the shopper's country.

---

## 3. REST API Reference (`/api/v1`)

### 3.1 Health & Discovery
* **`GET /api/v1/health`**
  * Returns Supabase connectivity, active Lightning rail (`lnbits` or `nwc`), ContextVM status, and per-relay Brainstorm circuit-breaker state.
* **`GET /api/v1/payments/discovery`**
  * Returns L402 satoshi pricing, protected REST routes, and ContextVM server metadata (`server_pubkey`, `announcement_kinds: [11316, 11317]`, `transport_kind: 25910`, `pmis: ["bitcoin-lightning-bolt11", "l402"]`, and MCP tool schemas).

### 3.2 Buyer & Public Marketplace Feeds
* **`GET /api/v1/feeds/favorites`** *(alias: `/api/v1/feeds/featured`)*
  * **Query Params**: `country`, `region`, `min_wot` (float), `limit` (default `12`, max `48`).
  * **Behavior**: Returns `{products, merchants, events}` sampled via Efraimidis–Spirakis weighted random selection (`-LN(RANDOM()) / weight`) so high-WoT, checkout-ready items appear most frequently without static feed stagnation.
* **`GET /api/v1/feeds/search`**
  * **Query Params**:
    * `q`: Search keywords
    * `scope`: `all` *(default: returns separate `products` and `merchants` groups)* | `products` | `merchants` | `events` | `event_catalog`
    * `category`: Filter by product `t` tag
    * `merchant_pubkey`: Scope search to one merchant's catalog
    * `market` & `occurrence`: Required when `scope=event_catalog` (searches only Organizer-approved + `terms_hash`-verified booth SKUs)
    * `country`, `region`: Shopper delivery/pickup location context
    * `observer`: Optional 64-hex WoT observer override
    * `limit`, `offset`
  * **Resilience Pipeline**: `cache_fresh` → `brainstorm_live` (reconciling `0`, `30402`, `30409` into Supabase) → `cache_stale_fallback` → `postgres_local_fallback`.
* **`GET /api/v1/feeds/categories`**
  * Lists active predefined Brainstorm category searches (`slug`, `display_name`, `brainstorm_query`, `cached_item_count`, `last_preloaded_at`).
* **`GET /api/v1/feeds/categories/{slug}`**
  * **Query Params**: `q` (optional sub-search within category), `country`, `min_wot`, `limit`.
  * Serves preloaded Brainstorm category coordinates hydrated with Shared Foundation rules.
* **`GET /api/v1/feeds/events`**
  * **Query Params**: `q`, `include_ended` (`true|false`, default `false`), `limit`.
  * Orders `active` Event Markets first (`start_ts <= now < end_ts`), then `upcoming` (`start_ts ASC`), then `ended` (when `include_ended=true`).
* **`GET /api/v1/feeds/events/{marketRef}/catalog`**
  * **Path Param**: `marketRef` — full coordinate `30409:<organizer_pubkey>:<market_d>` or `<market_d>`.
  * **Query Params**: `occurrence` (coordinate or `d` tag), `merchant_pubkey` (for booth QR codes), `q`, `limit`, `offset`.
  * **Behavior**: Queries `public.v_verified_event_catalog` enforcing the PR #15 Three-Layer Redesign rules:
    1. `kind: 30409` market is `open` and `merchant_pubkey` is in `admitted_pubkeys`.
    2. `kind: 31922/31923` occurrence is `active`.
    3. `kind: 30410` booth has `status = 'accepted'` AND `terms_valid = TRUE` (`SHA256([start, end, location, collection_mode, collection_policy, rate_bps])`).
    4. Returns effective event price (booth override or inherited `30402` base price), event quantity (`null` = confirmation required, `0` = sold out), `handoff_mode`, `pickup_label`, and `booth_30410_event_id` for checkout pinning.
* **`GET /api/v1/feeds/following?pubkey=<64-hex>`**
  * Returns chronological active listings from merchants followed (`kind: 3`) by `pubkey`.

### 3.3 Enriched Merchant Profiles & Tagging
* **`GET /api/v1/merchants/{pubkey}`**
  * **Query Params**: `fields` — comma-separated sparse fieldset: `profile`, `payment`, `wot`, `policies`, `hours`, `tags`, `shipping`, `events`, `social` (omit `fields` to return all sections; pass `?fields=shipping,payment` during checkout!).
* **`POST /api/v1/merchants/{pubkey}/tags`**
  * **Body**: Signed Nostr `kind: 1985` (NIP-32 Label) event JSON containing `["p", "<pubkey>"]` and `["l", "<tag>", "<namespace>"]`.
  * **Behavior**: Verifies Schnorr signature, saves to `nostr_events` + `entity_tags` + `profiles.brainstorm_tags`, and publishes upstream to `BRAINSTORM_TAG_RELAYS`.

### 3.4 Merchant Telemetry (NIP-98 Protected)
* **`GET /api/v1/merchant/me/telemetry`**
  * **Header**: `Authorization: Nostr <base64(signed_kind_27235_event)>`
  * **Returns**: Subscription tier & expiry, `active_listings / active_listing_cap`, itemized `shopping_readiness` checklist booleans, and `wot_score` visibility eligibility.

### 3.5 L402 Payment & Subscription Endpoints
* **`POST /api/v1/subscriptions/upgrade`** *(L402 Protected)*
  * **Unpaid Request**: Returns `HTTP 402 Payment Required` with header:
    `WWW-Authenticate: L402 macaroon="<base64>", invoice="<bolt11>"`
    and JSON `{amount_sats, payment_hash, invoice, macaroon, expires_at}`.
  * **Paid Retry**: Send `Authorization: L402 <macaroon>:<hex_preimage>` with JSON body `{"pubkey": "<64-hex>"}`. Atomically marks challenge `consumed` and upgrades merchant to `pro` (`active_listing_cap = PRO_TIER_LISTING_CAP` for 30 days).
* **`GET /api/v1/payments/status/{paymentHash}`**
  * Polls Supabase + LNBits/NWC `LookupInvoice` and returns `{settled, preimage, amount_sats, payment_hash}`.
* **`POST /api/v1/webhooks/lnbits`**
  * Verifies `X-Webhook-Secret` in constant time and marks `payment_challenges` settled on instant LNBits callback.
* **`GET /api/v1/pro/wot/export`** & **`GET /api/v1/pro/feeds/firehose`** *(L402 Protected)*
  * Per-request Lightning-monetized bulk feeds for external indexers and autonomous agents.

---

## 4. WebSocket Protocol (`wss://`) & ContextVM MCP over Nostr

### 4.1 Khatru Nostr Relay Policies
* **NIP-11**: `GET /` with `Accept: application/nostr+json`.
* **NIP-42 Protected Gift Wraps (`kind: 1059`)**:
  * Any `REQ` or `COUNT` requesting `kind: 1059` MUST specify a single `#p` tag AND have completed NIP-42 `AUTH` for that exact `#p` pubkey; otherwise Khatru sends `AUTH` challenge + `["CLOSED", subId, "auth-required: ..."]`.
  * `PreventBroadcast` blocks live `kind: 1059` fan-out to any WebSocket not authenticated as the `#p` recipient.
* **Write Gates (`OnEvent`)**:
  * Validates `30402`, `30406`, `30409`, `30410`, and `31922/31923` schemas before storage.
  * Rejects commerce writes when `profiles.wot_score < MIN_PUBLISH_WOT_SCORE` or `policy_status = 'blocked'`.
  * Rejects new `30402` product `d`-tags when `active_count >= active_listing_cap` (while permitting updates/stock edits to existing `d`-tags).
* **NIP-50 Search over WebSocket**:
  * Sending `["REQ", "s1", {"kinds": [30402], "search": "espresso"}]` invokes the 4-tier Brainstorm -> Cache -> Postgres search pipeline. Passing `"search": "espresso observer:me"` after NIP-42 `AUTH` searches through the caller's own WoT perspective.

### 4.2 ContextVM Discovery (CEP-6) & Paid MCP over Nostr (CEP-8)
* **Announcements**: On startup, Conduit signs and publishes replaceable **CEP-6** `kind: 11316` (Server Info) and `kind: 11317` (Tools List with `["cap", "tool:<name>", "<sats>", "sats"]`, `["pmi", "bitcoin-lightning-bolt11"]`, `["pmi", "l402"]`, and `["payment_interaction", "explicit_gating"]`).
* **Transport (`kind: 25910`)**: Accepts plaintext JSON-RPC 2.0 or **NIP-44 v2** encrypted JSON-RPC 2.0 addressed via `["p", "<RELAY_PUBKEY>"]`:
  * **Free Tools**: `search_marketplace`, `get_merchant_profile`
  * **Paid Tools**: `upgrade_merchant_subscription`, `export_wot_dataset`
  * Supports **CEP-8 `explicit_gating`** (`-32002 Payment Required` with BOLT11 + L402 options), **CEP-8 `transparent`** (`notifications/payment_required` + async `LookupInvoice` settlement + `notifications/payment_accepted`), and **`direct_payment`** (`["direct_payment", "l402", "<macaroon>:<preimage>"]`).
