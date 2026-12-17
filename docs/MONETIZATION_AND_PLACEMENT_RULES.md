# JSON Monetization, Paid Feeds & Product Placement Ruleset Guide

Because exact commercial policies for paid data feeds, subscriber perks, field redactions, and promoted product placement evolve over time, ACE Relay decouples these business rules into a declarative JSON ruleset:

* **Default File**: `config/monetization_rules.json` (set via `MONETIZATION_RULES_PATH` in `.env`)
* **Live Supabase Override**: `public.monetization_rulesets` (`is_active = TRUE`, polled automatically every 60 seconds when `MONETIZATION_LOAD_FROM_DB=true`)
* **Public Inspection Endpoint**: `GET /api/v1/payments/ruleset` (and summarized in `GET /api/v1/payments/discovery`)

## Active listing quotas

| Self-hosted plan | Tier ID | Default active records per pubkey |
| --- | --- | ---: |
| Journeyman | `free` | 21 |
| Artisan | `pro` | 210 |
| Patron | `enterprise` | 2,100 |

Each active kind `30402` address counts once across direct publishes and imports from any relay. A parent and four variations use five slots. Editing or replaying the same active address uses no additional slot. Draft, hidden and sold records use none. Deletion frees a slot. Reactivation requires an available slot.

Free and expired accounts use `FREE_TIER_LISTING_CAP`. New paid grants take their cap from the selected ruleset. Existing paid grants keep their stored limits. If a merchant is over the limit, ACE keeps their records and permits updates or removals, but blocks additions until usage drops below the limit.

Check deployment overrides and any active Supabase ruleset before rollout. The migration updates matching legacy caps in the version 1 default template and leaves other rulesets alone.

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
      "active_listing_cap": 21,
      "placement_boost_multiplier": 1.0,
      "entitled_capabilities": ["feed:favorites", "feed:search", "feed:categories", "feed:events", "feed:following"]
    },
    "pro": {
      "display_name": "Pro Merchant & Agent Subscriber",
      "price_sats": 21000,
      "duration_days": 30,
      "active_listing_cap": 210,
      "placement_boost_multiplier": 1.15,
      "entitled_capabilities": ["feed:favorites", "feed:search", "feed:firehose", "wot:export", "feed:custom:verified_ready"]
    },
    "enterprise": {
      "display_name": "Enterprise Indexer & Aggregator",
      "price_sats": 100000,
      "duration_days": 30,
      "active_listing_cap": 2100,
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
