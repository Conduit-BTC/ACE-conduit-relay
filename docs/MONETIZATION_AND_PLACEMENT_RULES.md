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

## Managed accounts

[Account Management grant templates](contracts/turnkey_account_grants.json) are a separate provisioning input. The offer ID supplies the administrative `tier` label. Each role supplies its own complete values. Account Management assigns actual pubkeys, terms and an opaque reference. There is no relay invoice for these grants.

| Managed offer | Personal keys at 21 each | Stores | Listings per store | Open markets per store | Merchants per market | Organizer fees |
|---|---|---:|---:|---:|---:|---|
| Explorer | Owner | 1 | 42 | 0 | 0 | No |
| Pioneer | Owner | 1 | 210 | 1 | 25 | No |
| Pioneer+ | Owner | 1 | 420 | 1 | 25 | No |
| Renaissance | Owner and up to two assigned members | 3 | 690 | 2 | 100 | Yes |

All granted keys include `wot:personal`. Personal keys have no hosting rights. Management-only roles issue no grant. Pioneer and Pioneer+ each include up to two management keys.

Conduit advertises Explorer, Pioneer and Renaissance. Pioneer customers can upgrade to Pioneer+ (`pioneer_plus`) for $32/month or $320/year. Account Management issues its complete grants through the same replacement operation as every other plan change. Store capacity stays with its signing key.

For example, a trusted account writer can supply a Renaissance store with this parameterized statement. The four bindings are the public key, billing reference, start and end.

```sql
SELECT private.replace_grant($1, 'renaissance', 'turnkey_account', $2, NULL,
    $3, $4, 690, 2, 100, true, ARRAY['wot:personal'], 1);
```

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

The application policy applies to `feed:*`, `merchant:profile` and `wot:export`. Search, favorites (including featured), categories, events, event catalogs, following and merchant profiles retain their current prices. The standard routes have no new fees. The existing app-key gate still applies where configured. A disabled capability stays disabled. User subscriptions, personal WoT, event hosting and placement purchases are independent.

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
