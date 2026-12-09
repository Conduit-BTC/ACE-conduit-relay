-- ============================================================================
-- Seed Data: Conduit V1 Predefined Brainstorm Category Feeds
-- (Conduit Feeds V1 Scope: Categories are predefined Brainstorm searches)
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
