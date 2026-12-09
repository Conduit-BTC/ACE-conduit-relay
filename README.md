# Conduit Marketplace Relay (`newrelay`)

A unified Go Nostr relay and marketplace feed server built on **Khatru** (`fiatjaf.com/nostr/khatru`) and **Supabase (PostgreSQL)** implementing:

* **Brainstorm NIP-50 & NIP-85 Integration**: Queries Brainstorm (`observer:<CONDUIT_ROOT_OBSERVER_PUBKEY> sort:rank`), ingests NIP-85 (`kind: 30382`) Web of Trust assertions and NIP-32 (`kind: 1985`) store tags, intersects/reconciles upstream NIP-99 (`kind: 30402`) product listings with Conduit's catalog, and maintains a **4-tier offline resilience cache** (`cache_fresh` → `brainstorm_live` → `cache_stale_fallback` → `postgres_local_fallback`).
* **Shared Foundation & Shopping Readiness**: Enforces policy/WoT floors, prioritizes unilateral-checkout-ready merchants & products, and filters physical listings by shopper country/region (`?country=`, `X-Shopper-Country`, `CF-IPCountry`).
* **PR #15 Three-Layer Event Markets Redesign**: Full support for NIP-52 schedules (`31922/31923/31924`), organizer rosters (`30409` with `direct | split | custodial` settlement), and prune-safe per-occurrence merchant booths (`30410` verified via deterministic `terms_hash`).
* **Dual Payment & Discovery Rail**: Pluggable **LNBits** or **NWC (NIP-47)** Lightning backend powering both **L402** (HTTP 402 Macaroon + BOLT11) REST endpoints and **ContextVM** (CEP-6 `11316`/`11317` discovery + CEP-8 `25910` NIP-44 encrypted MCP tool calls).

## Quick Start

```bash
# 1. Start local Supabase (or point DATABASE_URL at hosted Supabase :6543 pooler)
supabase start && supabase db reset

# 2. Configure environment
cp .env.example .env
# Edit .env with DATABASE_URL, RELAY_PRIVKEY/PUBKEY, L402_SECRET_KEY, and LNBITS or NWC_URI

# 3. Run tests & start the relay + REST API
make test
make run
```

* **WebSocket & NIP-11**: `ws://localhost:3334`
* **REST API**: `http://localhost:3334/api/v1/health`
* **Full API & Protocol Spec**: `docs/API_AND_WEBSOCKET_SPEC.md`
* **Supabase Setup & Security Hardening**: `docs/SUPABASE_SECURITY_AND_OPS.md`
