# ACE relay permissions and pricing

ACE applies one set of permissions to each signing public key. The relay sells direct service through L402 and ContextVM. Conduit Account Management assigns managed grants. Each issuer provides all values to [the same atomic write](SUPABASE_SECURITY_AND_OPS.md#one-current-grant-per-public-key). A change of issuer replaces the row. Neither plan labels nor sources select privileges.

These rules apply to ACE services, storage and publishing. A subscription has no authority over a Nostr key or events elsewhere. On expiry, ACE reverts to baseline permissions. Existing events remain valid and this change performs no deletion. Retention, transfer timing, credits and other subscription lifecycle decisions are separate.

## Direct checkout

The [relay ruleset](../config/monetization_rules.json) contains direct prices, delivery rules and placement settings. Set `MONETIZATION_RULES_PATH` for a different file. If `MONETIZATION_LOAD_FROM_DB=true`, ACE checks `public.monetization_rulesets` for an active override every 60 seconds. Inspect `GET /api/v1/payments/ruleset` or `GET /api/v1/payments/discovery`. A ruleset change affects subsequent purchases. Catalog lookups never reconstruct an issued grant.

| Direct plan | Sats per 30 days | Conduit WoT required | Active listings | Open markets | Merchants per market | Organizer fees | Personal WoT |
|---|---:|---|---:|---:|---:|---|---|
| Journeyman | Free | Yes (plus NIP-42) | 21 | 0 | 0 | No | No |
| Craftsman | 4,200 | No | 69 | 0 | 0 | No | Yes |
| Artisan | 11,111 | No | 210 | 1 | 25 | No | Yes |
| Guildmaster | 21,000 | No | 690 | 2 | 100 | Yes | Yes |
| Patron | 42,000 | No | 1,200 | 3 | 250 | Yes | Yes |

## Listing admission

Paid direct and Managed grants bypass the Conduit WoT requirement. Without an active grant, ACE allows Journeyman publishing (up to 21 active kind 30402 records) only when the publishing key belongs to Conduit's WoT (and authenticates via NIP-42 on direct WebSocket writes). An active grant supplies `active_listing_cap`, including an explicit zero. Each distinct author and `d` tag counts once regardless of originating relay. Parents and individual variations each use one slot. Replays and edits of active records do not consume more. Hiding or deleting frees a slot. Reactivation needs space. ACE serializes the count and write per key.

## Market admission

Creating or replacing a kind 30409 market requires positive `open_market_cap` and `merchants_per_market_cap` on the organizer key. Calendar events, booth participation and author deletions stay independent. Existing market reads do not require a current hosting grant.

ACE serializes writes by organizer. Count other open coordinates, including upcoming markets, and distinct admitted merchant keys. Editing a market does not consume another slot. Closing or deleting releases the slot. A positive collection rate requires `commercial_hosting_allowed`. Apply the same checks to local writes and imports.

## Personal search

Shared Conduit discovery is free. Require an authenticated key with `wot:personal` for personal search. For a friend's perspective, both keys need that permission and must currently follow one another via kind 3. Check before using even a cached result.

## Application and user access

A shopper can use Conduit Market without buying an API license. The application supplies the infrastructure access. Buying a merchant plan does not entitle a marketplace operator to bulk data. A single public key may act in both capacities, with independent checks.

| Application mode | Outside caller | Allowlisted app |
| --- | --- | --- |
| `public` | Existing app gate and free limits | Full delivery |
| `nip98_free` | Authenticated caller required | Same authentication requirement |
| `app_or_l402` | Pay per request, with an optional redacted custom-feed preview | Full delivery without an invoice |
| `l402_per_call` on a feed | Pay per request without preview | Full delivery without an invoice |
| `app_only` | Denied | Full delivery |

The application policy applies to `feed:*`, `lookup:*`, `merchant:profile`, `merchant:profile_enriched` and `wot:export`. Each successful billable request covers one page at the schedule below (across HTTP L402 and ContextVM CEP-8). Conduit Market's verified service key pays no fees. User subscriptions, personal WoT, event hosting and placement purchases are independent.

| Marketplace API | Capability | Max per request | Price (sats) |
|---|---|---:|---:|
| Category directory (`GET /api/v1/feeds/categories`) | `feed:categories` | All active | Free |
| Basic merchant profile (`GET /api/v1/merchants/{pubkey}`) | `merchant:profile` | 1 merchant | Free |
| Individual product lookup (`GET /api/v1/products/{coordinate}`) | `lookup:product` | 1 product | Free |
| Individual event lookup (`GET /api/v1/events/{marketRef}`) | `lookup:event` | 1 event | Free |
| Shopping-ready free sample (`GET /api/v1/feeds/custom/verified_ready`) | `feed:custom:verified_ready` | 5 products (cached, country only) | Free |
| Product / merchant / unified / store search (`GET /api/v1/feeds/search`) | `feed:search` | 24 (combined for `scope=all`) | 2 |
| Event discovery (`GET /api/v1/feeds/events`) | `feed:events` | 24 events | 2 |
| Category product feed (`GET /api/v1/feeds/categories/{slug}`) | `feed:category_products` | 24 products | 2 |
| Following feed (`GET /api/v1/feeds/following`) | `feed:following` | 24 products | 2 |
| Featured products & merchants (`GET /api/v1/feeds/favorites`) | `feed:favorites` | 48 combined | 5 |
| Verified event market catalog (`GET /api/v1/feeds/events/{marketRef}/catalog` or `scope=event_catalog`) | `feed:event_catalog` | 48 products | 5 |
| Enriched merchant profile (`GET /api/v1/merchants/{pubkey}?view=enriched`) | `merchant:profile_enriched` | 1 merchant | 5 |
| Merchant trust dataset (`GET /api/v1/pro/wot/export`) | `wot:export` | 500 merchants | 10 |
| Shopping-ready product feed (`GET /api/v1/feeds/custom/verified_ready?full=true`) | `feed:custom:verified_ready` | 100 products | 15 |
| Ranked product snapshot (`GET /api/v1/pro/feeds/firehose`) | `feed:firehose` | 250 products | 25 |

**Rollout**

1. Set `CONDUIT_FEED_APP_PUBKEYS` to the service public keys for Conduit Market (comma-separated npub or hex). Empty grants no waivers. Keep signing keys on the service backend. An origin, shared app key, query argument or unsigned public key cannot waive a charge.
2. Send a fresh NIP-98 proof in `X-Conduit-App-Auth` for each REST feed GET. For personal search also send the shopper’s own proof in `X-Nostr-Auth`. The app signature never supplies the user identity. ContextVM checks the verified request signer. A paid app request does not grant personal WoT.
3. Use the application modes above. User grant flags, plan names and wildcards cannot waive data charges.
4. Check `/api/v1/payments/ruleset`. Test a 402 challenge and single-use redemption, then verify that a signed Conduit Market request receives `allowlisted_app`. For the shopping-ready preview use `?full=true` to request an invoice. No recurring API plans are issued.

---

## Product Placement & Promoted Slots Guardrails

* **Default Posture**: `placement.promoted_slots.enabled` and `placement:boost.enabled` ship set to **`false`** so feeds remain 100% organic until product placement policy is finalized.
* **Turning Placement On Later**:
  1. Set `capabilities["placement:boost"].enabled = true` and `placement.promoted_slots.enabled = true` in `config/monetization_rules.json` (or `public.monetization_rulesets`).
  2. Merchants can purchase time-bounded boosts via `POST /api/v1/placements/boost` (`L402`), or admins can insert rows into `public.paid_placements`.
  3. **Web of Trust Safety Floor (`min_wot_for_placement`)**: Even when promoted slots are enabled, ACE Relay refuses both purchase and feed rendering for any merchant whose `profiles.wot_score < min_wot_for_placement` or `policy_status != 'allowed'`.
  4. **Transparent Disclosure**: Every returned card includes `"placement": "organic"` or `"placement": "<disclosure_label>"` (`"promoted"`).
