# ACE Relay (Agentic Commerce Engine Relay) — REST API, WebSocket, L402 & ContextVM Specification

## 1. Strict Separation of Concerns: Frontend Apps vs. ACE Relay

**ACE Relay** (**Agentic Commerce Engine Relay**) implements a **single unified release** where key custody, cryptographic signing, and live checkout verification stay strictly in client applications and agents, while trust-ranked discovery, Brainstorm reconciliation, offline resilience caching, and Lightning API gating live in the Go Khatru relay.

| Surface | Owns (Client-Side) | Consumes on ACE Relay (Server-Side) |
| :--- | :--- | :--- |
| **Buyer App (`apps/market`)** | • NIP-07 / NIP-46 / ephemeral guest signing<br>• **Live checkout authority check**: Feed results are marked `non_reservable_display_only: true` — adding to cart / paying fetches live `30402`/`30406`/`30410` + `kind:5` deletion checks directly over WebSocket<br>• NIP-17 / NIP-59 (`kind: 1059`) encrypted `kind: 16` order & `kind: 17` receipt construction (pinning `booth_30410_event_id`)<br>• Shopper country/region selector (`?country=` or `X-Shopper-Country`)<br>• Paying merchant Lightning / Spark / Cashu invoices directly (non-custodial) | • `GET /api/v1/feeds/favorites`<br>• `GET /api/v1/feeds/search`<br>• `GET /api/v1/feeds/categories` & `/{slug}`<br>• `GET /api/v1/feeds/events` & `/{marketRef}/catalog`<br>• `GET /api/v1/merchants/{pubkey}?fields=shipping,payment`<br>• `POST /api/v1/merchants/{pubkey}/tags` (`kind: 1985`)<br>• `wss://relay` (`REQ` with NIP-42 `AUTH` for `kind: 1059` inbox) |
| **Merchant & Organizer App (`apps/merchant`)** | • Local construction & signing of `kind: 0` (profile + policies + hours), `kind: 30078` (Conduit app settings), `kind: 30402` (static product catalog), `kind: 30406` (flat or `conduit_shipping_policy` weight-table shipping/pickup options), `kind: 30409` (event market roster), `kind: 30410` (per-occurrence booth & SKU stock with `terms_hash`), and `kind: 5` deletions<br>• Post-sale booth stock decrements by re-signing `kind: 30410` only (leaving `kind: 30402` untouched)<br>• NIP-98 (`kind: 27235`) HTTP Auth signing for private telemetry<br>• Paying L402 / ContextVM Lightning challenges via WebLN / NWC (`13194`/`23194`/`23195`) | • `wss://relay` (`EVENT` publish gated by WoT & effective tier cap, default `21` free)<br>• `GET /api/v1/merchant/me/telemetry` (NIP-98)<br>• `POST /api/v1/subscriptions/upgrade` (L402)<br>• `GET /api/v1/payments/status/{paymentHash}` |
| **Autonomous AI Agents & External Consumers** | • Discovering ACE Relay via Nostr `kind: 11316` & `11317` (ContextVM CEP-6) or `GET /api/v1/payments/discovery`<br>• Paying Lightning challenges via L402 HTTP headers or ContextVM CEP-8 (`explicit_gating`, `transparent`, or `direct_payment` over `kind: 25910`) | • `wss://relay` (`kind: 25910` NIP-44 encrypted MCP JSON-RPC)<br>• `GET /api/v1/payments/discovery`<br>• `GET /api/v1/pro/wot/export` (L402)<br>• `GET /api/v1/pro/feeds/firehose` (L402) |

*(Note: Custom Domain & Subdomain Resolution Middleware is intentionally excluded.)*

---

## 2. Shared Foundation Rules Applied Across All Feeds

1. **Conduit ROOT Perspective (`CONDUIT_ROOT_OBSERVER_PUBKEY`)**: All Brainstorm NIP-50 searches default to `observer:<CONDUIT_ROOT_OBSERVER_PUBKEY> sort:rank` (recalculated every ~2 hours upstream), with free access to the shared perspective.
2. **Moderation & WoT Floor**: Automatically excludes `policy_status = 'blocked'` records and authors below `MIN_DISCOVER_WOT_SCORE`. When Brainstorm's `observer:` search returns hits before an explicit `kind: 30382` assertion has synced, ACE Relay seeds a conservative rank-ordered WoT floor (`0.10..0.35`) until `30382` arrives.
3. **Shopping Readiness Prioritization**:
   * **Merchant Ready (`merchant_shopping_ready`)**: Complete `kind: 0` (`name`/`display_name` + `about` + `picture`) AND valid `lud16` AND at least one published `kind: 30406` shipping/pickup policy.
   * **Product Ready (`product_shopping_ready`)**: At least one image + valid variant parent link + valid price + (`digital` format OR (`weight`/`dim` + `shipping_option`/pickup location)).
   * Unilateral-checkout-ready items (`merchant_shopping_ready AND product_shopping_ready`) sort above unready items, while keeping unready merchants discoverable below for onboarding.
4. **Shopper Location Eligibility**: Extracted in priority order from `?country=US&region=US-TX` → `X-Shopper-Country` header → `CF-IPCountry` / `X-Vercel-IP-Country` edge IP header. Excludes physical listings whose resolved `30406` `shippable_countries` exclude the shopper's country.

---

## 3. REST API Reference (`/api/v1`)

### 3.1 Health & Discovery
* **`GET /api/v1/health`**
  * Returns Supabase connectivity, active Lightning rail (`lnbits` or `nwc`), ContextVM status, and per-relay Brainstorm circuit-breaker state.
* **`GET /api/v1/payments/discovery`**
  * Returns L402 satoshi pricing, active ruleset metadata (`ruleset_id`, `ruleset_version`, `ruleset_source`, `tiers`, `placement`), protected REST routes, and ContextVM server metadata (`server_pubkey`, `announcement_kinds: [11316, 11317]`, `transport_kind: 25910`, `pmis: ["bitcoin-lightning-bolt11", "l402"]`, and MCP tool schemas).
* **`GET /api/v1/payments/ruleset`**
  * Returns the complete active JSON monetization, subscriber entitlement, delivery redaction, and placement policy (`config/monetization_rules.json` or active `public.monetization_rulesets` override). See [`MONETIZATION_AND_PLACEMENT_RULES.md`](./MONETIZATION_AND_PLACEMENT_RULES.md).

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
    * `observer`: Omit for free Conduit ranking. For personalized product and merchant search, sign with NIP-98 and select `me` or a 64-hex key. WebSocket clients use NIP-42 and ContextVM uses the signed caller. Inline `observer:me` and `observer:<hex>` follow the same rules.
  * **Paid perspectives** — A paid user can use their own perspective. Access to another key requires both keys to have active paid grants and both current kind 3 contact lists on ACE to name the other key. ACE checks before every fresh cache read, live query or fallback. Missing authentication returns HTTP 401, denied access returns 403 and an unavailable permission store returns 503.
  * **Grant contract** — ACE recognizes active, in-term `craftsman`, `artisan`, `guildmaster` and `patron` grants or an explicit `wot:personal` capability on a paid grant. Eligible sources are `l402`, `contextvm_cep8`, `turnkey_account` and `self_hosted_account`. The account sources require the grant-source migration in PR #6. Explorer includes basic merchant access and `wot:personal`. A profile label, wildcard alone or one-off data purchase cannot unlock a perspective.
    * `limit` (max `100`), `offset`
  * **4-Tier Resilience Pipeline**:
    1. `cache_fresh`: Fresh `public.brainstorm_search_cache` hit (`expires_at > NOW()`).
    2. `brainstorm_live`: Live NIP-50 query to `BRAINSTORM_SEARCH_RELAYS`, verifying Schnorr signatures and reconciling `0`, `30402`, `30409` into Supabase.
    3. `cache_stale_fallback`: Long-term cached Brainstorm results (`stale_until > NOW()`, default 30 days) if Brainstorm goes offline or disappears.
    4. `postgres_local_fallback`: Local PostgreSQL `tsvector` (`websearch_to_tsquery`) + cached `wot_score` + `readiness_score` ranking.
  * **Personal WoT** — ACE queries an existing perspective. Brainstorm handles calculation and refresh separately. On an upstream outage ACE uses the same observer's cache first. If only local ranking is available, REST and ContextVM report `observer_fallback: true`, the original `requested_observer_pubkey`, and the root `observer_pubkey` actually used. Personal WebSocket searches return no substitute events because NIP-50 cannot report that distinction.
  * A completed personal search with no hits returns `source: "brainstorm_empty"`. It provides no evidence of whether a calculation exists. Personal search cannot be combined with `include:spam`, which waives observer filtering.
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
    3. `kind: 30410` booth has `status = 'accepted'` AND `terms_valid = TRUE` (`SHA256([start, end, location, collection_mode, collection_policy, rate_bps])`). If an organizer changes schedule, venue, or fee rate on `31922/31923` or `30409`, ACE Relay automatically recomputes `terms_valid` and drops invalidated booths until re-signed.
    4. Returns effective event price (booth override or inherited `30402` base price), event quantity (`null` = confirmation required, `0` = sold out), `handoff_mode`, `pickup_label`, and `booth_30410_event_id` for checkout pinning.
* **`GET /api/v1/feeds/following?pubkey=<64-hex>`**
  * Returns chronological active listings from merchants followed (`kind: 3`) by `pubkey` (or `pubkey=me` when authenticated via NIP-98).
* **`GET /api/v1/feeds/custom/{feedKey}`**
  * Dynamically serves any custom feed (`feed:custom:<feedKey>`) defined in `config/monetization_rules.json` or `public.monetization_rulesets`, enforcing its configured `access_mode` (`public`, `nip98_free`, `app_or_l402`, `l402_per_call`, `app_only`), limits, WoT floor, and unpaid field redactions without code changes.

### 3.3 Enriched Merchant Profiles & Tagging
* **`GET /api/v1/merchants/{pubkey}`**
  * **Query Params**: `fields` — comma-separated sparse fieldset: `profile`, `payment`, `wot`, `policies`, `hours`, `tags`, `shipping`, `events`, `social` (omit `fields` to return all sections; pass `?fields=shipping,payment` during checkout to minimize payload size).
  * **Shipping Options Schema**: Each item in `shipping_options` includes `pricing_mode` (`"flat"` or `"calculated"`), `base_price` (numeric for flat-rate options including `0` for explicit free shipping; `null` for `conduit_shipping_policy` weight-table policies without a top-level `price` tag), `constraints`, and parsed `shipping_policy` when present.
* **`POST /api/v1/merchants/{pubkey}/tags`**
  * **Body**: Signed Nostr `kind: 1985` (NIP-32 Label) event JSON containing `["p", "<pubkey>"]` and `["l", "<tag>", "<namespace>"]`.
  * **Behavior**: Verifies Schnorr signature, saves to `nostr_events` + `entity_tags` + `profiles.brainstorm_tags`, and publishes upstream to `BRAINSTORM_TAG_RELAYS`.

### 3.4 HTTP REST Authentication (NIP-98 Configurable via `.env`)
* **`.env` Controls**:
  * `NIP98_AUTH_ENABLED=true|false` *(default: `true`)* — Master switch for NIP-98 (`kind: 27235`) verification across REST endpoints.
  * `NIP98_PROTECT_ALL_REST=false|true` *(default: `false`)* — When `true`, requires NIP-98 on **all** feed and merchant REST reads (except `/health`, `/payments/discovery`, `/webhooks/lnbits`, and L402-paid routes).
  * `NIP98_REQUIRE_ON_UPGRADE=false|true` *(default: `false`)* — When `true`, requires cryptographic NIP-98 pubkey ownership proof on `POST /api/v1/subscriptions/upgrade`.
* **Header Formats**: Accepts `Authorization: Nostr <base64_kind_27235>` **or** `X-Nostr-Auth: Nostr <base64_kind_27235>` (allowing NIP-98 identity proof and `Authorization: L402 <mac>:<preimage>` payment proof on the exact same HTTP request).
* **Anti-Replay & Body Integrity**: Every signed `kind: 27235` event ID is **strictly single-use** (`ReplayGuard`), validated for exact host + `RequestURI()` + HTTP method + `±NIP98_MAX_SKEW_SEC` timestamp window + constant-time `SHA256(body) == payload_tag`.
* **`GET /api/v1/merchant/me/telemetry`**
  * Returns effective subscription tier & expiry, `active_listings / active_listing_cap` (free and expired accounts use the configured `JOURNEYMAN_TIER_LISTING_CAP`, default `21`; active paid entitlements preserve their granted cap), itemized `shopping_readiness` checklist booleans, and `wot_score` visibility eligibility.

### 3.5 Hardened L402 Money Layer & Subscription Endpoints
* **Money-Layer Hardening**:
  * **Atomic Single-Use Ledger Consumption**: Every L402 token across `/subscriptions/upgrade`, `/pro/wot/export`, `/pro/feeds/firehose`, and ContextVM `direct_payment` executes a single row-locked `UPDATE ... WHERE status IN ('pending','settled') AND capability = $3 AND amount_sats >= $4` to `'consumed'` — eliminating double-spend races, cross-endpoint 10-sat → 21,000-sat downgrade attacks, and unminted hash forgeries.
  * **Macaroon Caveats**: Signed with `L402_SECRET_KEY` (weak/placeholder keys rejected) binding `capability`, `amount_sats`, `expires_at`, and optional `pubkey`.
  * **Invoice-Mint Flood Protection**: Per-IP/pubkey token-bucket rate limiter (`PAYMENT_RATE_LIMIT_PER_MIN`), unexpired pending invoice reuse, and `MAX_PENDING_CHALLENGES_PER_ACTOR` cap prevent LNBits/NWC channel/API exhaustion.
  * **Cryptographic Webhook & NWC Verification**: LNBits webhooks (`X-Webhook-Secret` header only) require either `SHA256(preimage) == payment_hash` or live `LookupInvoice` confirmation; NWC `23195` responses verify Schnorr signatures against `WalletPubkey`.
* **`POST /api/v1/subscriptions/upgrade`** *(L402 Protected)*
  * **Unpaid Request**: Returns `HTTP 402 Payment Required` with `WWW-Authenticate: L402 macaroon="<base64>", invoice="<bolt11>"`.
  * **Paid Retry**: Send `Authorization: L402 <macaroon>:<hex_preimage>` with JSON body `{"pubkey": "<64-hex>", "tier": "artisan"}`. Atomically marks `payment_challenges` `consumed`, inserts an auditable row in `public.subscriber_entitlements`, and updates `public.profiles`.
* **`POST /api/v1/placements/boost`** *(JSON Ruleset + L402 Protected)*
  * Inert (`403`) while `placement.promoted_slots.enabled = false` in `monetization_rules.json`. When enabled, charges `boost_price_sats` via L402, verifies merchant `wot_score >= min_wot_for_placement`, and records an active promoted slot in `public.paid_placements`.
* **`GET /api/v1/payments/status/{paymentHash}`**
  * Validates 64-hex `paymentHash` against known relay challenges (blocking SSRF/path-traversal and arbitrary wallet probing) and polls Supabase + LNBits/NWC `LookupInvoice`.
* **`POST /api/v1/webhooks/lnbits`**
  * Verifies `X-Webhook-Secret` header in constant time + cryptographic preimage or upstream `LookupInvoice` before marking `pending` challenges `settled`.
* **`GET /api/v1/pro/wot/export`** & **`GET /api/v1/pro/feeds/firehose`**
  * The default prices are 10 sats per WoT export and 25 sats per product snapshot. A user subscription grants neither. ContextVM applies the same export rule to the verified event signer.
  * The shopping-ready custom feed has a five-item redacted preview. Request `GET /api/v1/feeds/custom/verified_ready?full=true` to get the 15-sat L402 challenge. Retry with the payment token.
  * For first-party access, sign the exact GET request with a configured service key and send `X-Conduit-App-Auth: Nostr <base64 NIP-98 event>`. A separate user signature is required for personalized search. See [application policy and rollout](./MONETIZATION_AND_PLACEMENT_RULES.md#2-application-and-user-access).

---

## 4. WebSocket Protocol (`wss://`) & ContextVM MCP over Nostr

### 4.1 Khatru Nostr Relay Policies & Configurable NIP-42 Auth
* **`.env` Controls for NIP-42 WebSocket Auth**:
  * `NIP42_AUTH_ENABLED=true|false` *(default: `true`)* — Master on/off toggle for NIP-42 `AUTH` over WebSockets. When `true`, ACE Relay proactively issues `["AUTH", "<challenge>"]` on WebSocket connect so clients can authenticate optionally or when required.
  * `NIP42_AUTH_MODE`:
    * `"giftwrap"` *(default)*: Allows optional NIP-42 `AUTH` on all connections (enabling `observer:me` search) and **strictly enforces** `#p` recipient `AUTH` on `kind: 1059` `REQ`, `COUNT`, and live `PreventBroadcast`, as well as sender or `#p` recipient `AUTH` on private direct-message, order, wallet, and remote-signer kinds (`4`, `13`–`17`, `23194`, `23195`, `24133`). Ephemeral kinds (`20000`–`29999`) are never persisted to PostgreSQL.
    * `"writes"`: Requires NIP-42 `AUTH` on **all `EVENT` writes** (`ev.PubKey` must match an authenticated socket pubkey, or any authenticated pubkey on the socket for ephemeral-sender `kind: 1059` gift wraps) + `kind: 1059` and `kind: 4`/`13`–`17` read/broadcast protection.
    * `"all"`: Full authenticated WebSocket relay — requires NIP-42 `AUTH` for every `REQ`, `COUNT`, and `EVENT`.
* **Anti-Spam, Protocol & DoS Defenses**:
  * Connection-level IP rate limiting (`WS_CONN_RATE_LIMIT_PER_MIN`), per-IP + per-pubkey event rate limiting (`WS_EVENT_RATE_LIMIT_PER_MIN`), strict marketplace kind allowlist (accepting signed Conduit commerce, NIP-78 `30078` app data, and NIP-47 `13194`/`23194`/`23195` events while rejecting unsolicited `kind: 1` social notes, auth credential kinds `22242`/`24242` on `EVENT`, and spoofed `11316/11317` announcements), `MAX_EVENT_TAGS` & filter array bounds (with expanded Conduit bounds for `30406` `country`/`region` up to 260, `conduit_shipping_policy` up to 64 KB, and `30402` `conduit_shipping_adjustments` up to 16 KB), on-demand NIP-85 (`kind: 30382`) WoT hydration across configured NIP-85 relays, author-only NIP-09 `AllowDeleting`, and optional NIP-13 PoW on `kind: 1059` (`MIN_GIFTWRAP_POW_BITS`).
* **NIP-50 Search over WebSocket**:
  * Sending `["REQ", "s1", {"kinds": [30402], "search": "espresso"}]` invokes the 4-tier Brainstorm → Cache → Postgres search pipeline (and never emits `kind: 1059`). Passing `"search": "espresso observer:me"` after NIP-42 `AUTH` searches through a paid caller's own WoT perspective.

### 4.2 ContextVM Discovery (CEP-6) & Paid MCP over Nostr (CEP-8)
* **Announcements**: On startup, ACE Relay signs and publishes replaceable **CEP-6** `kind: 11316` (Server Info) and `kind: 11317` (Tools List with `["cap", "tool:<name>", "<sats>", "sats"]`, `["pmi", "bitcoin-lightning-bolt11"]`, `["pmi", "l402"]`, and `["payment_interaction", "explicit_gating"]`).
* **Transport (`kind: 25910`)**: Accepts plaintext JSON-RPC 2.0 or **NIP-44 v2** encrypted JSON-RPC 2.0 addressed via `["p", "<RELAY_PUBKEY>"]`:
  * **Free Tools**: `search_marketplace`, `get_merchant_profile`
  * **Paid Tools**: `upgrade_merchant_subscription`, `export_wot_dataset`
  * Supports **CEP-8 `explicit_gating`** (`-32002 Payment Required` with BOLT11 + L402 options), **CEP-8 `transparent`** (`notifications/payment_required` + async `LookupInvoice` settlement + `notifications/payment_accepted`), and **`direct_payment`** (`["direct_payment", "l402", "<macaroon>:<preimage>"]`).

---

## 5. Identified Architectural & Protocol Gaps (and Mitigations)

1. **Enriched Merchant Profile Fields Lack a Finalized Public Nostr NIP (`Conduit Feeds V1 Scope`)**:
   * *Gap*: Fields like `return_policy`, `cancellation_policy`, `opening_hours`, `service_areas`, and `linked_social_pubkey` are required by the Merchant Profile feed, whereas Open Markets currently standardizes `payment_preference` on `kind: 0` and shipping options on `kind: 30406`.
   * *Mitigation*: `ParseProfile` extracts these from both `kind: 0` JSON keys and explicit tags (`return_policy`, `service_area`, `social_pubkey`), and automatically aggregates `service_areas` from published `kind: 30406` `country` tags. Require bidirectional cryptographic cross-signing before displaying `linked_social_pubkey` as verified in UI.
2. **PR #15 Upstream (`kind: 31925` + `30402` offer tags) vs. Three-Layer Redesign (`kind: 30410` Booths)**:
   * *Gap*: Upstream Open Markets PR #15 remains an evolving specification, and legacy Conduit deployments also used `kind: 3841` causal organizer grants.
   * *Mitigation*: `ParseEventMarket` accepts both the 3-layer redesign (`status`, `schedule`, 5-element `collection` with `direct|split|custodial`) and legacy PR #15 (`event_market`, `a`).
3. **Collection-Inherited Shipping (`kind: 30405`)**:
   * *Gap*: Open Markets allows `30402` products to inherit shipping policies via `30405` collections (`30405:<pubkey>:<d>`). ACE Relay currently resolves direct `30406` references on `30402`.
   * *Recommendation*: Index `kind: 30405` `shipping_option` tags into a `product_collections` lookup table if merchants adopt collection-level shipping inheritance.
4. **Brainstorm Cold-Start Sparsity (~2-Hour Recalculation Window)**:
   * *Gap*: Newly onboarded merchants followed by Conduit's root account take up to ~2 hours for Brainstorm to recalculate.
   * *Recommendation*: Keep `MIN_PUBLISH_WOT_SCORE` modest (`0.05`) or grant team-followed merchants an immediate onboarding role override so they can publish their initial catalog without waiting for Brainstorm's batch window.
5. **Multi-Instance Horizontal WebSocket Fan-Out**:
   * *Gap*: Storing `kind: 1059` gift wraps in Supabase solves single-disk durability and stored `REQ` queries across N nodes, whereas live Khatru `BroadcastEvent` push is in-process per instance.
   * *Recommendation*: Run a single ACE Relay instance initially, or bridge `OnEventSaved` across nodes using PostgreSQL `LISTEN/NOTIFY` when horizontally scaling WebSocket connections.
