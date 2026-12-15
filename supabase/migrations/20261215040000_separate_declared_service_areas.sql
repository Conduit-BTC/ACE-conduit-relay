-- ============================================================================
-- Migration 008: Separate Profile-Declared Service Areas From Shipping-Derived Areas
-- `public.profiles.service_areas` merges declared kind:0 `service_area` tags with
-- countries from shipping policies and previously accumulated stale countries from
-- replaced policies. Merchant discovery's independent profile-area branch must only
-- trust declared areas, so store them separately and rebuild `service_areas`.
-- ============================================================================

ALTER TABLE public.profiles
    ADD COLUMN IF NOT EXISTS declared_service_areas TEXT[] NOT NULL DEFAULT '{}';

CREATE INDEX IF NOT EXISTS idx_profiles_declared_service_areas
    ON public.profiles USING GIN (declared_service_areas);

-- Backfill declared areas from the stored kind:0 `service_area` tags (mirrors domain.ParseProfile:
-- upper-cased codes plus the ISO-3166-1 prefix of ISO-3166-2 subdivisions). An explicit declaration replaces
-- earlier ones, matching ReconcileProfile. Only when the latest kind:0 omits the tags (ReconcileProfile then
-- retained earlier declarations) keep existing service_areas entries that no current shipping policy explains
-- (neither a listed country nor a policy origin); countries from since-deleted policies cannot be told apart.
UPDATE public.profiles p
SET declared_service_areas = COALESCE(
        (
            SELECT array_agg(DISTINCT area ORDER BY area)
            FROM (
                SELECT upper(btrim(code.value)) AS area
                FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p.raw_kind0_event->'tags') = 'array' THEN p.raw_kind0_event->'tags' ELSE '[]'::jsonb END) AS tag
                CROSS JOIN LATERAL jsonb_array_elements_text(CASE WHEN jsonb_typeof(tag) = 'array' THEN tag ELSE '[]'::jsonb END) WITH ORDINALITY AS code(value, ord)
                WHERE tag->>0 = 'service_area' AND code.ord > 1
                UNION
                SELECT split_part(upper(btrim(code.value)), '-', 1) AS area
                FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p.raw_kind0_event->'tags') = 'array' THEN p.raw_kind0_event->'tags' ELSE '[]'::jsonb END) AS tag
                CROSS JOIN LATERAL jsonb_array_elements_text(CASE WHEN jsonb_typeof(tag) = 'array' THEN tag ELSE '[]'::jsonb END) WITH ORDINALITY AS code(value, ord)
                WHERE tag->>0 = 'service_area' AND code.ord > 1
                  AND strpos(upper(btrim(code.value)), '-') > 0
                  AND length(split_part(upper(btrim(code.value)), '-', 1)) = 2
            ) declared
            WHERE area <> ''
        ),
        (
            SELECT array_agg(DISTINCT existing.area ORDER BY existing.area)
            FROM unnest(p.service_areas) AS existing(area)
            WHERE existing.area <> ''
              AND NOT EXISTS (
                  SELECT 1
                  FROM public.shipping_options s
                  WHERE s.pubkey = p.pubkey
                    AND (existing.area = ANY(s.countries)
                         OR existing.area = upper(btrim(COALESCE(s.constraints_json->>'origin_country', ''))))
              )
        ),
        '{}'::text[]);

-- Rebuild service_areas from declared areas plus current shipping policy countries (drops stale derived countries).
UPDATE public.profiles p
SET service_areas = COALESCE((
        SELECT array_agg(DISTINCT area ORDER BY area)
        FROM (
            SELECT unnest(p.declared_service_areas) AS area
            UNION
            SELECT unnest(s.countries) AS area
            FROM public.shipping_options s
            WHERE s.pubkey = p.pubkey
              AND COALESCE(s.constraints_json->>'destination_scope', '') NOT IN ('worldwide', 'international_only', 'unresolved')
        ) combined
        WHERE area <> ''
    ), '{}'::text[]);
