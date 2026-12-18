-- ============================================================================
-- Seed Data: ACE Relay Predefined Brainstorm Categories & Ruleset Template
-- ============================================================================

INSERT INTO public.category_feeds (slug, display_name, description, brainstorm_query, sort_order, is_active)
VALUES
    ('hardware-security', 'Bitcoin & Hardware', 'Signing devices, nodes, cold storage plates, and mining gear', 'bitcoin hardware wallet Coldcard Jade Bitaxe node', 10, TRUE),
    ('coffee-tea', 'Coffee, Tea & Pantry', 'Specialty roasters, single-origin beans, honey, and shelf-stable goods', 'coffee beans espresso roast tea honey cacao', 20, TRUE),
    ('apparel-goods', 'Apparel & Leatherwork', 'Handmade clothing, boots, bags, and everyday carry', 'apparel shirt hoodie jacket leather bag boots', 30, TRUE),
    ('art-ceramics', 'Art, Prints & Ceramics', 'Handmade pottery, stoneware, fine art prints, and craft goods', 'ceramic stoneware mug art print sculpture handmade', 40, TRUE),
    ('books-zines', 'Books, Zines & Digital', 'Independent publishing, guides, software licenses, and digital downloads', 'book zine guide digital course ebook template', 50, TRUE),
    ('homestead-health', 'Homestead & Apothecary', 'Tallow balm, soaps, regeneratively raised goods, and wellness', 'tallow soap balm homestead organic beef jerky', 60, TRUE)
ON CONFLICT (slug) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    description = EXCLUDED.description,
    brainstorm_query = EXCLUDED.brainstorm_query,
    sort_order = EXCLUDED.sort_order,
    is_active = EXCLUDED.is_active,
    updated_at = NOW();

-- Seed baseline monetization ruleset template (`is_active = FALSE` so disk `config/monetization_rules.json`
-- governs until an admin edits and toggles `is_active = TRUE` in Supabase Studio).
INSERT INTO public.monetization_rulesets (id, version, name, description, is_active, rules_json)
VALUES (
    'ace-default-v1',
    1,
    'ACE Relay Default Monetization & Placement Template',
    'Toggle is_active = TRUE in Supabase Studio to hot-override config/monetization_rules.json within 60s.',
    FALSE,
    $json${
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
          "entitled_capabilities": ["feed:favorites", "feed:search", "feed:categories", "feed:events", "feed:following", "wot:personal", "feed:firehose", "wot:export", "feed:custom:verified_ready"]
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
        "feed:favorites": {
          "enabled": true,
          "access_mode": "public",
          "price_sats": 0,
          "allowed_tiers": ["free", "pro", "enterprise"],
          "delivery": { "free_max_limit": 48, "paid_max_limit": 100, "min_wot_score": 0.02, "require_shopping_ready": false, "redact_fields_when_unpaid": [] }
        },
        "feed:search": {
          "enabled": true,
          "access_mode": "public",
          "price_sats": 0,
          "allowed_tiers": ["free", "pro", "enterprise"],
          "delivery": { "free_max_limit": 100, "paid_max_limit": 250, "min_wot_score": 0.02, "require_shopping_ready": false, "redact_fields_when_unpaid": [] }
        },
        "feed:firehose": {
          "enabled": true,
          "access_mode": "subscriber_or_l402",
          "price_sats": 25,
          "allowed_tiers": ["pro", "enterprise"],
          "delivery": { "free_max_limit": 0, "paid_max_limit": 250, "min_wot_score": 0.02, "require_shopping_ready": false, "redact_fields_when_unpaid": [] }
        },
        "wot:export": {
          "enabled": true,
          "access_mode": "subscriber_or_l402",
          "price_sats": 10,
          "allowed_tiers": ["pro", "enterprise"],
          "delivery": { "free_max_limit": 0, "paid_max_limit": 500, "min_wot_score": 0.02, "require_shopping_ready": false, "redact_fields_when_unpaid": [] }
        },
        "feed:custom:verified_ready": {
          "enabled": true,
          "access_mode": "subscriber_or_l402",
          "price_sats": 15,
          "allowed_tiers": ["pro", "enterprise"],
          "query_filter": { "query": "", "category": "", "product_format": "" },
          "delivery": { "free_max_limit": 5, "paid_max_limit": 100, "min_wot_score": 0.15, "require_shopping_ready": true, "redact_fields_when_unpaid": ["merchant_wot_score", "brainstorm_tags"] }
        },
        "subscription:pro": { "enabled": true, "access_mode": "l402_per_call", "price_sats": 21000, "allowed_tiers": [] },
        "placement:boost": { "enabled": false, "access_mode": "l402_per_call", "price_sats": 1000, "allowed_tiers": ["pro", "enterprise"] }
      },
      "placement": {
        "prioritize_shopping_ready": true,
        "wot_weight": 0.60,
        "readiness_weight": 0.40,
        "enable_subscriber_placement_boost": false,
        "min_wot_for_placement": 0.10,
        "promoted_slots": { "enabled": false, "max_slots": 2, "disclosure_label": "promoted", "boost_price_sats": 1000, "boost_duration_hours": 24, "pinned_coordinates": [] }
      }
    }$json$::jsonb
)
ON CONFLICT (id) DO NOTHING;
