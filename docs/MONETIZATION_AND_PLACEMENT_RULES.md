# ACE relay permissions and pricing

ACE applies one set of permissions to each signing public key. The relay sells direct service through L402 and ContextVM. Conduit Account Management assigns managed grants. Each issuer provides all values to [the same atomic write](SUPABASE_SECURITY_AND_OPS.md#one-current-grant-per-public-key). A change of issuer replaces the row. Neither plan labels nor sources select privileges.

These rules apply to ACE services, storage and publishing. A subscription has no authority over a Nostr key or events elsewhere. On expiry, ACE reverts to baseline permissions. Existing events remain valid and this change performs no deletion. Retention, transfer timing, credits and other subscription lifecycle decisions are separate.

## Direct checkout

The [relay ruleset](../config/monetization_rules.json) contains direct prices, delivery rules and placement settings. Set `MONETIZATION_RULES_PATH` for a different file. If `MONETIZATION_LOAD_FROM_DB=true`, ACE checks `public.monetization_rulesets` for an active override every 60 seconds. Inspect `GET /api/v1/payments/ruleset` or `GET /api/v1/payments/discovery`. A ruleset change affects subsequent purchases. Catalog lookups never reconstruct an issued grant.

| Direct plan | Sats per 30 days | Active listings | Open markets | Merchants per market | Organizer fees | Personal WoT |
|---|---:|---:|---:|---:|---|---|
| Journeyman | Free | 21 | 0 | 0 | No | No |
| Craftsman | 4,200 | 69 | 0 | 0 | No | Yes |
| Artisan | 11,111 | 210 | 1 | 25 | No | Yes |
| Guildmaster | 21,000 | 690 | 2 | 100 | Yes | Yes |
| Patron | 42,000 | 1,200 | 3 | 250 | Yes | Yes |

## Listing admission

The baseline is 21 active kind 30402 records. An active grant supplies `active_listing_cap`, including an explicit zero. Each distinct author and `d` tag counts once regardless of originating relay. Parents and individual variations each use one slot. Replays and edits of active records do not consume more. Hiding or deleting frees a slot. Reactivation needs space. ACE serializes the count and write per key.

## Personal search

Shared Conduit discovery is free. Require an authenticated key with `wot:personal` for personal search. For a friend's perspective, both keys need that permission and must currently follow one another via kind 3. Check before using even a cached result.

## Product Placement & Promoted Slots Guardrails

* **Default Posture**: `placement.promoted_slots.enabled` and `placement:boost.enabled` ship set to **`false`** so feeds remain 100% organic until product placement policy is finalized.
* **Turning Placement On Later**:
  1. Set `capabilities["placement:boost"].enabled = true` and `placement.promoted_slots.enabled = true` in `config/monetization_rules.json` (or `public.monetization_rulesets`).
  2. Merchants can purchase time-bounded boosts via `POST /api/v1/placements/boost` (`L402`), or admins can insert rows into `public.paid_placements`.
  3. **Web of Trust Safety Floor (`min_wot_for_placement`)**: Even when promoted slots are enabled, ACE Relay refuses both purchase and feed rendering for any merchant whose `profiles.wot_score < min_wot_for_placement` or `policy_status != 'allowed'`.
  4. **Transparent Disclosure**: Every returned card includes `"placement": "organic"` or `"placement": "<disclosure_label>"` (`"promoted"`).
