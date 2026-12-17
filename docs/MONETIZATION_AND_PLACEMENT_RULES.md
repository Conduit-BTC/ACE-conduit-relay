# JSON Monetization, Paid Feeds & Product Placement Ruleset Guide

Because exact commercial policies for paid data feeds, subscriber perks, field redactions, and promoted product placement evolve over time, ACE Relay decouples these business rules into a declarative JSON ruleset:

* **Default File**: `config/monetization_rules.json` (set via `MONETIZATION_RULES_PATH` in `.env`)
* **Live Supabase Override**: `public.monetization_rulesets` (`is_active = TRUE`, polled automatically every 60 seconds when `MONETIZATION_LOAD_FROM_DB=true`)
* **Public Inspection Endpoint**: `GET /api/v1/payments/ruleset` (and summarized in `GET /api/v1/payments/discovery`)

---

## 1. JSON Ruleset Structure (`config/monetization_rules.json`)

```json
{
  "ruleset_id": "ace-default-v1",
  "version": 1,
  "tiers": {
    "free": {
      "display_name": "Free Merchant / Buyer",
      "price_sats": 0,
      "duration_days": 0,
      "active_listing_cap": 25,
      "placement_boost_multiplier": 1.0,
      "entitled_capabilities": ["feed:favorites", "feed:search", "feed:categories", "feed:events", "feed:following"]
    },
    "pro": {
      "display_name": "Pro Merchant & Agent Subscriber",
      "price_sats": 21000,
      "duration_days": 30,
      "active_listing_cap": 250,
      "placement_boost_multiplier": 1.15,
      "entitled_capabilities": ["feed:favorites", "feed:search", "feed:firehose", "wot:export", "feed:custom:verified_ready"]
    },
    "enterprise": {
      "display_name": "Enterprise Indexer & Aggregator",
      "price_sats": 100000,
      "duration_days": 30,
      "active_listing_cap": 5000,
      "placement_boost_multiplier": 1.25,
      "entitled_capabilities": ["*"]
    }
  },
  "capabilities": {
    "feed:custom:verified_ready": {
      "enabled": true,
      "access_mode": "subscriber_or_l402",
      "price_sats": 15,
      "allowed_tiers": ["pro", "enterprise"],
      "query_filter": {
        "query": "",
        "category": "",
        "product_format": ""
      },
      "delivery": {
        "free_max_limit": 5,
        "paid_max_limit": 100,
        "min_wot_score": 0.15,
        "require_shopping_ready": true,
        "redact_fields_when_unpaid": ["merchant_wot_score", "brainstorm_tags"]
      }
    }
  },
  "placement": {
    "prioritize_shopping_ready": true,
    "wot_weight": 0.60,
    "readiness_weight": 0.40,
    "enable_subscriber_placement_boost": false,
    "min_wot_for_placement": 0.10,
    "promoted_slots": {
      "enabled": false,
      "max_slots": 2,
      "disclosure_label": "promoted",
      "boost_price_sats": 1000,
      "boost_duration_hours": 24,
      "pinned_coordinates": []
    }
  }
}
```

---

## 2. Supported `access_mode` Policies

Every built-in capability (`feed:favorites`, `feed:search`, `feed:firehose`, `wot:export`, `subscription:pro`, `placement:boost`) and any custom feed (`feed:custom:<slug>` automatically served at `GET /api/v1/feeds/custom/{slug}`) supports five access modes:

| `access_mode` | Unpaid / Anonymous Caller | Active Paid Subscriber (NIP-98 or ContextVM Pubkey) | Per-Call L402 / CEP-8 Caller |
| :--- | :--- | :--- | :--- |
| `"public"` | Allowed (`free_max_limit`, applies `redact_fields_when_unpaid`) | Allowed (`paid_max_limit`, unredacted) | Allowed (`paid_max_limit`, unredacted) |
| `"nip98_free"` | `401 Unauthorized` | Allowed (`paid_max_limit`, unredacted) | Requires NIP-98 |
| `"subscriber_or_l402"` | Freemium preview if `free_max_limit > 0`; else `402 Payment Required` | **Free automatic bypass** (`subscriber_entitlement:<tier>`, unredacted) | `402` → `200 OK` (`l402_paid`, unredacted) |
| `"l402_per_call"` | `402 Payment Required` | `402 Payment Required` (strict per-call settlement) | `402` → `200 OK` (`l402_paid`) |
| `"subscriber_only"` | `401` / `403 Forbidden` | Allowed (`paid_max_limit`, unredacted) | `403 Forbidden` (subscription required) |

---

## 3. Product Placement & Promoted Slots Guardrails

* **Default Posture**: `placement.promoted_slots.enabled` and `placement:boost.enabled` ship set to **`false`** so feeds remain 100% organic until product placement policy is finalized.
* **Turning Placement On Later**:
  1. Set `capabilities["placement:boost"].enabled = true` and `placement.promoted_slots.enabled = true` in `config/monetization_rules.json` (or `public.monetization_rulesets`).
  2. Merchants can purchase time-bounded boosts via `POST /api/v1/placements/boost` (`L402`), or admins can insert rows into `public.paid_placements`.
  3. **Web of Trust Safety Floor (`min_wot_for_placement`)**: Even when promoted slots are enabled, ACE Relay refuses both purchase and feed rendering for any merchant whose `profiles.wot_score < min_wot_for_placement` or `policy_status != 'allowed'`.
  4. **Transparent Disclosure**: Every returned card includes `"placement": "organic"` or `"placement": "<disclosure_label>"` (`"promoted"`).

---

## 4. Hot-Updating Rules in Supabase Without Restarting ACE Relay

Insert or update an active ruleset in Supabase Studio SQL Editor — ACE Relay picks it up automatically within 60 seconds:

```sql
INSERT INTO public.monetization_rulesets (id, version, name, is_active, rules_json)
VALUES (
  'prod-policy-v2',
  2,
  'Q4 Paid Agent Feeds Policy',
  TRUE,
  '{
    "ruleset_id": "prod-policy-v2",
    "version": 2,
    "tiers": { ... },
    "capabilities": { ... },
    "placement": { ... }
  }'::jsonb
)
ON CONFLICT (id) DO UPDATE SET
  version = EXCLUDED.version,
  is_active = EXCLUDED.is_active,
  rules_json = EXCLUDED.rules_json;
```

### Hosting an event market

The signing organizer needs an active, unexpired grant for a tier listed in
`capabilities["event:host"].allowed_tiers` to create or replace a kind 30409
market on ACE. The default tiers are `pro` and `enterprise`. This applies to
local writes and imports. A wildcard on an old grant cannot bypass the list.
Calendar events, merchant booths (30410), deletions and reads do not require
this permission. Expiry blocks subsequent edits and leaves existing events intact.

If using a Supabase ruleset override, add the following entry under
`capabilities` before rollout. A missing or disabled policy, an empty tier
list or an access mode other than `subscriber_only` disables new market writes.

```json
"event:host": {
  "enabled": true,
  "access_mode": "subscriber_only",
  "price_sats": 0,
  "allowed_tiers": ["pro", "enterprise"]
}
```

#### Organizer limits

Copy these fields into each existing `tiers` entry if a Supabase ruleset
overrides the file. Missing or nonpositive caps disable hosting for that tier.
One active grant must cover all limits. Multiple grants do not add slots.

| Tier | `open_market_cap` | `merchants_per_market_cap` | `commercial_hosting_allowed` |
|---|---:|---:|---|
| Journeyman (`free`) | 0 | 0 | false |
| Artisan (`pro`) | 1 | 25 | false |
| Patron (`enterprise`) | 3 | 250 | true |

ACE counts open 30409 markets per signing pubkey, including upcoming markets.
A recurring series uses one slot per market regardless of the number of dates.
Editing the same market uses its existing slot. Close or delete it to free the
slot. A past calendar date alone does not close a market. The roster counts
distinct admitted merchant pubkeys, independent of booth and product counts.

Charging a fee requires Patron. ACE can enforce a positive `collection` rate
on a market, including optional and legacy rates. Use zero for a free market.
Voluntary tips separate from collection terms are allowed. Fixed booth fees,
tickets and off-platform arrangements are policy obligations that ACE cannot
verify from the rate. ACE rejects conflicting collection tags.

A downgrade leaves published markets visible. With an active hosting grant,
an organizer over quota can close an existing market or shrink a free roster
in steps without adding new merchants. Remove any positive rate to keep
editing an open market on Artisan. Deletion remains available after expiry.
