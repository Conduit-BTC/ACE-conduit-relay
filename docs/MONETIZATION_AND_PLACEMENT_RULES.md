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
      "entitled_capabilities": []
    },
    "pro": {
      "display_name": "Pro Merchant & Agent Subscriber",
      "price_sats": 21000,
      "duration_days": 30,
      "active_listing_cap": 250,
      "placement_boost_multiplier": 1.15,
      "entitled_capabilities": ["wot:personal"]
    },
    "enterprise": {
      "display_name": "Enterprise Indexer & Aggregator",
      "price_sats": 100000,
      "duration_days": 30,
      "active_listing_cap": 5000,
      "placement_boost_multiplier": 1.25,
      "entitled_capabilities": ["wot:personal"]
    }
  },
  "capabilities": {
    "feed:custom:verified_ready": {
      "enabled": true,
      "access_mode": "app_or_l402",
      "price_sats": 15,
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

## 2. Application and user access

A shopper can use Conduit Market without buying an API license. The application supplies the infrastructure access. Buying a merchant plan does not entitle a marketplace operator to bulk data. A single public key may act in both capacities, with independent checks.

| Application mode | Outside caller | Allowlisted app |
| --- | --- | --- |
| `public` | Existing app gate and free limits | Full delivery |
| `nip98_free` | Authenticated caller required | Same authentication requirement |
| `app_or_l402` | Pay per request, with an optional redacted custom-feed preview | Full delivery without an invoice |
| `l402_per_call` on a feed | Pay per request without preview | Full delivery without an invoice |
| `app_only` | Denied | Full delivery |

The application policy applies to `feed:*`, `merchant:profile` and `wot:export`. Search, favorites (including featured), categories, events, event catalogs, following and merchant profiles retain their current prices. The standard routes have no new fees. The existing app-key gate still applies where configured. A disabled capability stays disabled. User subscriptions, personal WoT, event hosting and placement purchases are independent.

**Rollout**

1. Set `CONDUIT_FEED_APP_PUBKEYS` to the service public keys for Conduit Market (comma-separated npub or hex). Empty grants no waivers. Keep signing keys on the service backend. An origin, shared app key, query argument or unsigned public key cannot waive a charge.
2. Send a fresh NIP-98 proof in `X-Conduit-App-Auth` for each REST feed GET. For personal search also send the shopper’s own proof in `X-Nostr-Auth`. The app signature never supplies the user identity. ContextVM checks the verified request signer. A paid app request does not grant personal WoT.
3. Deploy the updated binary to every replica before publishing new access modes in a shared override. Older builds do not recognize them. This build maps legacy feed modes `subscriber_or_l402` and `subscriber_only` to `app_or_l402` and `app_only` when loading rules. Existing ledger rows are unchanged. Paid user tiers, stored feed flags and wildcards no longer waive data charges. Review existing customer commitments before rollout.
4. Check `/api/v1/payments/ruleset`. Test a 402 challenge and single-use redemption, then verify that a signed Conduit Market request receives `allowlisted_app`. For the shopping-ready preview use `?full=true` to request an invoice. No recurring API plans are issued.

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
