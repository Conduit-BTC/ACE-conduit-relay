# ACE Relay — Architecture, Separation of Concerns & Data Flow Diagrams

## 1. Repository Structure & Module Boundaries

```text
ACE-conduit-relay/
├── .github/workflows/ci.yml         # CI build, vet, race tests & Docker build check
├── cmd/conduit-relay/main.go        # HTTP/WS server entrypoint, background workers & graceful shutdown
├── config/monetization_rules.json   # Configurable JSON ruleset for tiers, paid feeds, redaction & placement
├── internal/
│   ├── auth/                        # NIP-98 HTTP Auth (single-use anti-replay, SHA-256 payload, X-Nostr-Auth)
│   ├── brainstorm/                  # Brainstorm NIP-50/85 sync, circuit breaker & 4-tier cache
│   ├── config/                      # Environment loader (.env toggles for NIP-42, NIP-98, LNBits/NWC, limits)
│   ├── contextvm/                   # CEP-6 discovery (11316/11317) & CEP-8 paid MCP over Nostr (25910 NIP-44)
│   ├── db/                          # Supabase Supavisor (:6543) pgxpool & shared SQL eligibility predicates
│   ├── domain/                      # Updated NIP-99 (30402/30406) & PR #15 3-Layer Event Markets parsers
│   ├── e2e/                         # Opt-in live Supabase + Brainstorm full-stack E2E suite
│   ├── httpapi/                     # Chi REST router (/api/v1/*), ruleset gates, feeds, payments & geo-IP resolver
│   ├── payments/                    # LNBits + NWC (NIP-47) providers & atomic single-use L402 Macaroon service
│   ├── reconcile/                   # Shared raw event persistence & domain projection reconcilers
│   ├── relay/                       # Khatru WebSocket hooks, NIP-42 modes, kind allowlist & Postgres EventStore
│   ├── rules/                       # Hot-reloadable JSON Monetization, Entitlement & Placement Ruleset Engine
│   └── security/                    # Trusted-proxy CIDR IP extractor, token-bucket limiters, PoW & ReplayGuard
└── supabase/
    ├── migrations/                  # 6 ordered PostgreSQL 17 migrations (tables, indexes, triggers, RLS)
    └── seed.sql                     # Predefined Brainstorm category feeds
```

---

## 2. Unified Separation of Concerns (Client Apps vs. ACE Relay)

ACE Relay implements a **single unified release** (custom domain/subdomain host routing is intentionally excluded):

| Layer | Strict Responsibility Boundary |
| :--- | :--- |
| **Buyer Frontend App** | • **Non-custodial signing**: NIP-07, NIP-46, or ephemeral guest key (private keys never leave the client).<br>• **Display vs. Checkout Authority**: Treats `/api/v1/feeds/*` responses as `non_reservable_display_only: true` snapshots; performs a live WebSocket `REQ` (`30402`, `30406`, `30410`, `5`) before cart commit/payment.<br>• **Private Order Construction**: Builds NIP-17/59 (`kind: 1059`) encrypted `kind: 16` orders pinning `booth_30410_event_id` and pays merchants directly.<br>• **Location Context**: Passes `?country=` / `X-Shopper-Country` (or lets Cloudflare `CF-IPCountry` resolve automatically). |
| **Merchant / Organizer Frontend App** | • **Event Authoring & Signing**: Locally signs `kind: 0` (profile + policies + hours + `linked_social_pubkey`), `kind: 30402` (static shop catalog), `kind: 30406` (shipping/pickup options), `kind: 30409` (event market roster + `direct\|split\|custodial` fee terms), and `kind: 30410` (per-occurrence booth with `terms_hash`).<br>• **Contention-Free Event Sales**: Decrements flash-sale/livestream stock by re-signing `kind: 30410` only — leaving `kind: 30402` untouched.<br>• **Upgrades & Telemetry**: Signs NIP-98 (`kind: 27235`) for `/api/v1/merchant/me/telemetry` and pays L402 BOLT11 challenges via WebLN/NWC. |
| **Autonomous AI Agents** | • **Discovery**: Discovers ACE Relay tools and satoshi pricing via Nostr `kind: 11316` & `11317` (ContextVM CEP-6) or `GET /api/v1/payments/discovery` / `/api/v1/payments/ruleset`.<br>• **Execution & Settlement**: Invokes tools over WebSocket `kind: 25910` (CEP-8 `explicit_gating`, `transparent`, subscriber entitlement, or `direct_payment` L402) or HTTP L402 routes. |
| **ACE Khatru WebSocket (`wss://`)** | • **Protocol**: NIP-01, NIP-09 (`AllowDeleting`), NIP-11, configurable NIP-42 `AUTH` (`off\|giftwrap\|writes\|all`), NIP-45 `COUNT`, NIP-50 `search`, NIP-59 gift-wrap protection.<br>• **Write Gates**: Enforces marketplace kind allowlist, `MIN_PUBLISH_WOT_SCORE`, moderation status, `30402/30406/30409/30410` schema validation, and subscription `active_listing_cap`. |
| **ACE REST API (`/api/v1/*`)** | • **Shared Foundation & Ruleset**: Applies configurable NIP-98 auth, JSON ruleset access modes (`public`, `subscriber_or_l402`, `l402_per_call`, `subscriber_only`), WoT-guarded placement, field redactions, and shopper `shippable_countries` filtering. |

---

## 3. System & Data Flow Diagrams

### 3.1 End-to-End Ingestion, Reconciliation & Client Query Topology

```mermaid
flowchart TB
    subgraph Clients["Client Surfaces (Non-Custodial)"]
        Buyer["Buyer App<br/>(NIP-07 / NIP-46)"]
        Merchant["Merchant / Organizer App<br/>(NIP-07 / NIP-46 / NIP-98)"]
        Agent["Autonomous AI Agent<br/>(ContextVM MCP / L402)"]
    end

    subgraph Upstream["External Nostr & Lightning Infrastructure"]
        Brainstorm["Brainstorm Relays<br/>(NIP-50 Search + NIP-85 30382 WoT)"]
        LN["Lightning Backend<br/>(LNBits REST or NWC NIP-47)"]
    end

    subgraph ACERelay["ACE Relay (Go + Khatru + Chi)"]
        WS["Khatru WebSocket (wss://)<br/>NIP-42 Auth + Kind Allowlist + GiftWrap Guard"]
        REST["REST Feed & Payment API (/api/v1/*)<br/>NIP-98 Verifier + Geo-IP + Rate Limiters"]
        Rules["JSON Monetization & Placement Engine<br/>(config/monetization_rules.json + DB Sync)"]
        CtxVM["ContextVM Server<br/>(CEP-6 11316/11317 + CEP-8 25910 NIP-44)"]
        L402["Hardened L402 Service<br/>(Macaroon Caveats + Single-Use Consume)"]
        Reconciler["Domain Reconciler & 4-Tier Search<br/>(30402 / 30406 / 30409 / 30410 / terms_hash)"]
    end

    subgraph Supabase["Supabase PostgreSQL 17 (:6543 Supavisor)"]
        RawDB[("nostr_events +<br/>event_deletions")]
        CatalogDB[("profiles + marketplace_listings +<br/>shipping_options + v_verified_event_catalog")]
        CacheDB[("brainstorm_search_cache +<br/>wot_assertions_cache + category_feeds")]
        LedgerDB[("payment_challenges + subscriber_entitlements +<br/>paid_placements + monetization_rulesets")]
    end

    Buyer <-->|"REST Feeds & Live WS REQ<br/>(NIP-42 for kind:1059)"| WS
    Buyer -->|"GET /api/v1/feeds/*"| REST
    Merchant -->|"Publish 0/30402/30406/30409/30410"| WS
    Merchant -->|"NIP-98 Telemetry & L402 Upgrade"| REST
    Agent <-->|"kind:25910 Encrypted MCP"| CtxVM
    Agent -->|"L402 / NIP-98 Paid Feeds"| REST

    WS --> CtxVM
    WS --> Reconciler
    REST --> Rules
    CtxVM --> Rules
    Rules --> L402
    L402 <--> LN
    L402 <--> LedgerDB
    Rules <--> LedgerDB

    Brainstorm <-->|"Background Sync + Live NIP-50<br/>+ Outbound kind:1985 Tags"| Reconciler
    Reconciler <--> RawDB
    Reconciler <--> CatalogDB
    Reconciler <--> CacheDB
    REST --> CatalogDB
```

---

### 3.2 Brainstorm 4-Tier Offline Resilience Search Flow

When Brainstorm experiences latency, goes offline, or disappears permanently, ACE Relay degrades gracefully across four tiers without dropping search availability:

```mermaid
flowchart TD
    Req["Incoming Search Request<br/>(REST /api/v1/feeds/search or WS NIP-50)"] --> Norm["Normalize & Hash Query<br/>SHA256(scope|observer|q|category|merchant|country|min_wot|limit)"]
    Norm --> T1{"Tier 1: Fresh Cache?<br/>brainstorm_search_cache.expires_at > NOW()"}

    T1 -- "Hit" --> Hydrate["Hydrate from Supabase Catalog<br/>Apply WoT Floor + Geo Filter + JSON Placement/Delivery Rules"]
    T1 -- "Miss" --> CB{"Brainstorm Circuit<br/>Breaker Open?"}

    CB -- "Closed" --> T2["Tier 2: Live Brainstorm NIP-50 REQ<br/>'<query> observer:<ROOT> sort:rank'"]
    T2 --> LiveOK{"Signed Events<br/>Returned?"}

    LiveOK -- "Yes" --> Reconcile["Verify Schnorr Signatures -> Upsert nostr_events,<br/>profiles, marketplace_listings & brainstorm_search_cache"]
    Reconcile --> Hydrate

    CB -- "Open (>=3 failures)" --> T3
    LiveOK -- "Timeout / Empty / Offline" --> T3{"Tier 3: Stale Disaster Cache?<br/>brainstorm_search_cache.stale_until > NOW() (30d)"}

    T3 -- "Hit" --> Hydrate
    T3 -- "Miss" --> T4["Tier 4: Local Supabase PostgreSQL Fallback<br/>websearch_to_tsquery(search_tsv) + Cached wot_score + readiness_score"]
    T4 --> Hydrate
    Hydrate --> Resp["Return Ranked Feed Response<br/>with Provenance `source` Tag"]
```

---

### 3.3 Paid Subscriber, JSON Ruleset & L402 / ContextVM Money Flow

```mermaid
sequenceDiagram
    autonumber
    participant Caller as Caller (Merchant / Buyer / AI Agent)
    participant Gate as ACE Relay Ruleset Gate (REST or ContextVM)
    participant DB as Supabase (subscriber_entitlements & payment_challenges)
    participant LN as Lightning Backend (LNBits / NWC)

    Caller->>Gate: Request Capability (e.g. GET /api/v1/pro/wot/export or MCP tools/call)
    Gate->>Gate: Lookup CapabilityPolicy in JSON Ruleset (`access_mode`, `price_sats`, `delivery`)

    alt access_mode == "subscriber_or_l402" AND Caller has NIP-98 / 25910 Pubkey
        Gate->>DB: Check active `subscriber_entitlements` (status='active' & expires_at > NOW())
        alt Active Entitled Subscriber (e.g. Pro / Enterprise)
            DB-->>Gate: Entitled (tier="pro")
            Gate-->>Caller: 200 OK / MCP Result (Full Unredacted Data, Zero Per-Call Invoice)
        end
    end

    alt Unpaid & Free Preview Allowed (`free_max_limit > 0`, no L402 header)
        Gate-->>Caller: 200 OK Freemium Preview (Capped to `free_max_limit`, `redact_fields_when_unpaid` stripped)
    else Payment Required (`l402_per_call` or `subscriber_or_l402` without entitlement)
        Gate->>DB: Check rate limit & reuse unexpired pending challenge if present
        Gate->>LN: CreateInvoice(price_sats, memo, ttl)
        LN-->>Gate: bolt11 + payment_hash
        Gate->>DB: INSERT payment_challenges (status='pending', capability, amount_sats)
        Gate-->>Caller: HTTP 402 (WWW-Authenticate: L402 macaroon, invoice) / MCP -32002

        Note over Caller,LN: Caller pays BOLT11 via WebLN / NWC / Lightning Wallet -> receives 32-byte preimage
        Caller->>Gate: Retry with `Authorization: L402 <macaroon>:<preimage>` (or `direct_payment` tag)
        Gate->>Gate: Verify HMAC + Caveats (`capability`, `amount_sats`, `expires_at`, `pubkey`) + SHA256(preimage)==hash
        Gate->>DB: Atomic UPDATE payment_challenges SET status='consumed' WHERE status IN ('pending','settled')
        alt Upgrade Capability (`subscription:pro`)
            Gate->>DB: INSERT subscriber_entitlements -> Trigger updates profiles.subscription_tier & cap
        end
        Gate-->>Caller: 200 OK / MCP Result (Full Paid Data Delivered)
    end
```

---

### 3.4 PR #15 Three-Layer Event Markets & Prune-Safe `terms_hash` Verification

```mermaid
flowchart LR
    L1["Layer 1: Schedule Occurrence<br/>kind:31922 / 31923 / 31924<br/>(start, end, location)"] --> Hash["Deterministic Terms Tuple<br/>SHA256([start, end, location,<br/>mode, policy, rate_bps])"]
    L2["Layer 2: Organizer Market<br/>kind:30409<br/>(admitted_pubkeys, direct|split|custodial, rate_bps)"] --> Hash
    L3["Layer 3: Merchant Booth<br/>kind:30410<br/>(d=SHA256([market, occurrence]), terms_hash, SKU overrides & qty)"] --> Verify{"terms_hash ==<br/>Expected Hash?"}
    Hash --> Verify

    Verify -- "Match (terms_valid = TRUE)" --> View["v_verified_event_catalog<br/>(Joined with active 30402 + allowed Profile)"]
    Verify -- "Organizer Hiked Fee or Moved Time<br/>(terms_valid = FALSE)" --> Drop["Automatically Excluded from<br/>Event Catalog Until Merchant Re-Signs 30410"]
```
