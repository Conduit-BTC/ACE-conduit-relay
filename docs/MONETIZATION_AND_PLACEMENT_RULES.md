# JSON Monetization, Paid Feeds & Product Placement Ruleset Guide

Because exact commercial policies for paid data feeds, subscriber perks, field redactions, and promoted product placement evolve over time, ACE Relay decouples these business rules into a declarative JSON ruleset:

* **Default File**: `config/monetization_rules.json` (set via `MONETIZATION_RULES_PATH` in `.env`)
* **Live Supabase Override**: `public.monetization_rulesets` (`is_active = TRUE`, polled automatically every 60 seconds when `MONETIZATION_LOAD_FROM_DB=true`)
* **Public Inspection Endpoint**: `GET /api/v1/payments/ruleset` (and summarized in `GET /api/v1/payments/discovery`)

## Active listing quotas

| Self-hosted plan | Tier ID | Sats per 30 days | Active records per pubkey |
| --- | --- | ---: | ---: |
| Journeyman | `journeyman` | Free | 21 |
| Craftsman | `craftsman` | 4,200 | 69 |
| Artisan | `artisan` | 11,111 | 210 |
| Guildmaster | `guildmaster` | 21,000 | 690 |
| Patron | `patron` | 42,000 | 1,200 |

REST and ContextVM sell one grant per signing key. Both default to Artisan
when the buyer omits the tier. Send the tier ID explicitly for every purchase.
All four paid tiers include personal WoT. A user subscription never covers
a third party's feed invoice. Self-hosted capacity add-ons are deferred.

Each active kind `30402` address counts once across direct publishes and imports from any relay. A parent and four variations use five slots. Editing or replaying the same active address uses no additional slot. Draft, hidden and sold records use none. Deletion frees a slot. Reactivation requires an available slot.

Free and expired accounts use `JOURNEYMAN_TIER_LISTING_CAP`. New paid grants take their cap from the selected ruleset. ACE uses the cap on the grant for each store. If a merchant is over the limit, ACE keeps their records and permits updates or removals, but blocks additions until usage drops below the limit.

Check deployment overrides and any active Supabase ruleset before rollout. Apply the profile migration and load the complete five-tier catalog before enabling purchases. Seeding skips existing rows. Replace any active override with the reviewed tier IDs, subscription prices and hosting policy. Check `ARTISAN_TIER_PRICE_SATS` and verify discovery against both purchase paths.

---

## Managed grants

[turnkey_account_grants.json](contracts/turnkey_account_grants.json) is the
price-free reference for Conduit Account Management. It describes the relay
rights included in each offer. ACE does not load it at runtime. USD prices,
billing, team assignments, wallet setup and NIP-05 provisioning belong to
the account service. Keep the offers out of the direct purchase ruleset.

Each `count` is the maximum number of distinct keys eligible for that role.
Only issue a grant after the account service verifies the key and assignment.
The two assigned Renaissance members come from the six managers. Other
managers get no grant. A store signs publications made on its behalf.

Conduit Account Management issues one active, dated `turnkey_account` row per
covered key after the grant-source migration. Always write the exact
`active_listing_cap` and `wot:personal` capability. ACE uses the stored cap
for a paid store even when it differs from the direct purchase default.

| Covered key | ACE tier | Stored cap | Open markets |
| --- | --- | ---: | ---: |
| Owner or one of two assigned Renaissance team members | `journeyman` with explicit paid WoT | 21 | 0 |
| Explorer store | `craftsman` | 42 | 0 |
| Pioneer store | `artisan` | 210 or 420 with one top-up | 1 |
| Each of three Renaissance stores | `guildmaster` | 690 | 2 |

Management-only keys get no grant from the account. Only the signing store
consumes hosting and listing capacity. Update the Pioneer store's cap in
place. Two 210 grants do not add. Personal keys retain the baseline listing
limit and need an active paid row to unlock personal discovery. The free
tier name alone confers no paid benefits. Conduit handles team membership,
USD billing, service identities and wallets outside the relay. Direct
purchases never include the managed store top-up.

### Example ledger row for an Explorer store

The trusted backend resolves the offer and writes the grant to
`public.subscriber_entitlements` using the schema from #6. Example values
for the reference, key and dates are illustrative. The profile must exist.

```json
{
  "source": "turnkey_account",
  "external_subscription_id": "example_subscription_001",
  "pubkey": "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798",
  "tier": "craftsman",
  "active_listing_cap": 42,
  "entitled_capabilities": ["wot:personal"],
  "starts_at": "2027-01-01T00:00:00Z",
  "expires_at": "2027-02-01T00:00:00Z",
  "status": "active",
  "payment_hash": null
}
```

Keep writes server-side. A customer request must never supply its own
grant, price, status or expiry. No new public endpoint or database privilege
is needed. Several grants share a billing reference, so target changes by
source, reference, pubkey and the specific grant ID. Preserve unrelated rows.
The direct checkout helper accepts only L402 and ContextVM sources and
extends only direct terms. Account grants use the service's paid-through date.
A managed and direct grant can overlap. Do not add the two listing caps.

## 1. JSON Ruleset Structure (`config/monetization_rules.json`)

```json
{
  "ruleset_id": "ace-default-v1",
  "version": 1,
  "tiers": {
    "journeyman": {
      "display_name": "Journeyman",
      "price_sats": 0,
      "duration_days": 0,
      "active_listing_cap": 21,
      "open_market_cap": 0,
      "merchants_per_market_cap": 0,
      "commercial_hosting_allowed": false,
      "placement_boost_multiplier": 1.0,
      "entitled_capabilities": []
    },
    "craftsman": {
      "display_name": "Craftsman",
      "price_sats": 4200,
      "duration_days": 30,
      "active_listing_cap": 69,
      "open_market_cap": 0,
      "merchants_per_market_cap": 0,
      "commercial_hosting_allowed": false,
      "placement_boost_multiplier": 1.0,
      "entitled_capabilities": ["wot:personal"]
    },
    "artisan": {
      "display_name": "Artisan",
      "price_sats": 11111,
      "duration_days": 30,
      "active_listing_cap": 210,
      "open_market_cap": 1,
      "merchants_per_market_cap": 25,
      "commercial_hosting_allowed": false,
      "placement_boost_multiplier": 1.15,
      "entitled_capabilities": ["wot:personal"]
    },
    "guildmaster": {
      "display_name": "Guildmaster",
      "price_sats": 21000,
      "duration_days": 30,
      "active_listing_cap": 690,
      "open_market_cap": 2,
      "merchants_per_market_cap": 100,
      "commercial_hosting_allowed": true,
      "placement_boost_multiplier": 1.0,
      "entitled_capabilities": ["wot:personal"]
    },
    "patron": {
      "display_name": "Patron",
      "price_sats": 42000,
      "duration_days": 30,
      "active_listing_cap": 1200,
      "open_market_cap": 3,
      "merchants_per_market_cap": 250,
      "commercial_hosting_allowed": true,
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
3. Deploy the updated binary to every replica before publishing new access modes in a shared override. Older builds do not recognize them. This build maps legacy feed modes `subscriber_or_l402` and `subscriber_only` to `app_or_l402` and `app_only` when loading rules. User tiers, feed flags on a user grant and wildcards cannot waive data charges.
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

### Hosting an event market

The signing organizer needs an active, unexpired grant for a tier listed in
`capabilities["event:host"].allowed_tiers` to create or replace a kind 30409
market on ACE. The default tiers are `artisan`, `guildmaster` and `patron`. This applies to
local writes and imports. A wildcard in the ledger cannot bypass the list.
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
  "allowed_tiers": ["artisan", "guildmaster", "patron"]
}
```

#### Organizer limits

Copy these fields into each existing `tiers` entry if a Supabase ruleset
overrides the file. Missing or nonpositive caps disable hosting for that tier.
One active grant must cover all limits. Multiple grants do not add slots.

| Tier | `open_market_cap` | `merchants_per_market_cap` | `commercial_hosting_allowed` |
|---|---:|---:|---|
| Journeyman (`journeyman`) | 0 | 0 | false |
| Craftsman (`craftsman`) | 0 | 0 | false |
| Artisan (`artisan`) | 1 | 25 | false |
| Guildmaster (`guildmaster`) | 2 | 100 | true |
| Patron (`patron`) | 3 | 250 | true |

ACE counts open 30409 markets per signing pubkey, including upcoming markets.
A recurring series uses one slot per market regardless of the number of dates.
Editing the same market uses its existing slot. Close or delete it to free the
slot. A past calendar date alone does not close a market. The roster counts
distinct admitted merchant pubkeys, independent of booth and product counts.

Charging a fee requires Guildmaster or Patron. ACE can enforce a positive `collection` rate
on a market, including optional and legacy rates. Use zero for a free market.
Voluntary tips separate from collection terms are allowed. Fixed booth fees,
tickets and off-platform arrangements are policy obligations that ACE cannot
verify from the rate. ACE rejects conflicting collection tags.

A downgrade leaves published markets visible. With an active hosting grant,
an organizer over quota can close an existing market or shrink a free roster
in steps without adding new merchants. Remove any positive rate to keep
editing an open market on Artisan. Deletion remains available after expiry.
