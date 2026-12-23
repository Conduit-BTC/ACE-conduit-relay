-- ============================================================================
-- Align event booth verification with the Open Markets event market spec:
-- all-day (kind:31922) dates in terms_hash, deterministic booth d tags, and
-- occurrence membership, end time, collection consent, and handoff checks in
-- the verified catalog.
-- ============================================================================

ALTER TABLE public.calendar_occurrences
    ADD COLUMN IF NOT EXISTS start_date TEXT,   -- kind:31922 only, YYYY-MM-DD
    ADD COLUMN IF NOT EXISTS end_date   TEXT;   -- kind:31922 only, exclusive; NULL when omitted

-- Backfill all-day occurrences. Rows without usable dates keep NULL end_ts and stay out of the catalog.
WITH published AS (
    SELECT o.coordinate,
           (SELECT t->>1 FROM jsonb_array_elements(o.raw_event->'tags') t WHERE t->>0 = 'start' LIMIT 1) AS start_date,
           (SELECT t->>1 FROM jsonb_array_elements(o.raw_event->'tags') t WHERE t->>0 = 'end' LIMIT 1) AS end_date
    FROM public.calendar_occurrences o
    WHERE o.kind = 31922
), usable AS (
    SELECT coordinate, start_date, NULLIF(end_date, '') AS end_date
    FROM published
    WHERE start_date ~ '^\d{4}-\d{2}-\d{2}$' AND pg_input_is_valid(start_date, 'date')
      AND (COALESCE(end_date, '') = '' OR (end_date ~ '^\d{4}-\d{2}-\d{2}$' AND pg_input_is_valid(end_date, 'date') AND end_date > start_date))
)
UPDATE public.calendar_occurrences o
SET start_date = u.start_date,
    end_date = u.end_date,
    start_ts = EXTRACT(EPOCH FROM (u.start_date || ' 00:00:00+00')::timestamptz)::bigint - 14 * 3600,
    end_ts = EXTRACT(EPOCH FROM (COALESCE(u.end_date, u.start_date) || ' 00:00:00+00')::timestamptz)::bigint
             + CASE WHEN u.end_date IS NULL THEN 24 * 3600 ELSE 0 END + 12 * 3600
FROM usable u
WHERE o.coordinate = u.coordinate;

-- Recompute stored booth verification with the canonical serialization (to_json leaves &, <, > unescaped).
UPDATE public.merchant_booths mb
SET terms_valid = (
        (SELECT COUNT(*) FROM jsonb_array_elements(o.raw_event->'tags') t WHERE t->>0 = 'location') <= 1
        AND mb.terms_hash = encode(sha256(convert_to(
            '[' || CASE WHEN o.kind = 31922
                        THEN to_json(COALESCE(o.start_date, ''))::text || ',' || to_json(COALESCE(o.end_date, ''))::text
                        ELSE COALESCE(o.start_ts, 0)::text || ',' || COALESCE(o.end_ts, 0)::text END
            || ',' || to_json(o.location)::text
            || ',' || to_json(m.collection_mode)::text
            || ',' || to_json(m.collection_policy)::text
            || ',' || m.collection_rate_bps::text || ']', 'UTF8')), 'hex')
    )
FROM public.event_markets m, public.calendar_occurrences o
WHERE m.coordinate = mb.market_coordinate
  AND o.coordinate = mb.occurrence_coordinate;

CREATE OR REPLACE VIEW public.v_verified_event_catalog
WITH (security_invoker = true) AS
SELECT
    em.coordinate AS market_coordinate,
    em.d_tag AS market_d,
    em.title AS market_title,
    em.organizer_pubkey,
    em.collection_mode,
    em.collection_rate_bps,
    occ.coordinate AS occurrence_coordinate,
    occ.d_tag AS occurrence_d,
    occ.title AS occurrence_title,
    occ.start_ts,
    occ.end_ts,
    occ.location AS occurrence_location,
    mb.coordinate AS booth_coordinate,
    mb.event_id AS booth_event_id,
    mb.merchant_pubkey,
    CASE WHEN pickup.matches THEN mb.handoff_mode END AS handoff_mode,
    CASE WHEN pickup.matches THEN mb.pickup_label END AS pickup_label,
    mb.terms_hash,
    bo.product_coordinate,
    bo.quantity AS event_quantity,
    COALESCE(bo.override_price_amount, ml.price_amount) AS effective_price_amount,
    CASE WHEN bo.override_price_amount IS NOT NULL THEN bo.override_price_currency ELSE ml.price_currency END AS effective_price_currency,
    CASE WHEN bo.override_price_amount IS NOT NULL THEN bo.override_price_frequency ELSE ml.price_frequency END AS effective_price_frequency,
    (bo.override_price_amount IS NOT NULL) AS is_event_price_override,
    ml.title AS product_title,
    ml.summary AS product_summary,
    ml.product_type,
    ml.product_format,
    ml.image_urls,
    ml.product_shopping_ready,
    p.display_name AS merchant_display_name,
    p.name AS merchant_name,
    p.picture AS merchant_picture,
    p.wot_score AS merchant_wot_score,
    p.merchant_shopping_ready
FROM public.event_markets em
JOIN public.merchant_booths mb
    ON mb.market_coordinate = em.coordinate
   AND mb.status = 'accepted'
   AND mb.terms_valid = TRUE
   AND mb.d_tag = encode(sha256(convert_to(
           '[' || to_json(mb.market_coordinate)::text || ',' || to_json(mb.occurrence_coordinate)::text || ']', 'UTF8')), 'hex')
   AND (
        (mb.collection_mode IS NULL AND em.collection_policy = 'optional')
        OR (mb.collection_mode = em.collection_mode
            AND mb.collection_policy = em.collection_policy
            AND mb.collection_rate_bps = em.collection_rate_bps
            AND COALESCE(mb.collection_terms, '') = em.collection_terms)
   )
JOIN public.calendar_occurrences occ
    ON occ.coordinate = mb.occurrence_coordinate
   AND occ.status = 'active'
   AND occ.organizer_pubkey = em.organizer_pubkey
   AND occ.end_ts > EXTRACT(EPOCH FROM NOW())
   AND (
        occ.coordinate = em.schedule_coordinate
        OR EXISTS (
            SELECT 1
            FROM public.calendar_occurrences cal
            WHERE cal.coordinate = em.schedule_coordinate
              AND cal.kind = 31924
              AND cal.status = 'active'
              AND cal.organizer_pubkey = em.organizer_pubkey
              AND occ.coordinate = ANY(cal.member_coordinates)
        )
   )
JOIN public.booth_offers bo
    ON bo.booth_coordinate = mb.coordinate
JOIN public.marketplace_listings ml
    ON ml.coordinate = bo.product_coordinate
   AND ml.status = 'active'
   AND ml.policy_status = 'allowed'
JOIN public.profiles p
    ON p.pubkey = mb.merchant_pubkey
   AND p.policy_status = 'allowed'
CROSS JOIN LATERAL (
    SELECT EXISTS (
        SELECT 1
        FROM jsonb_array_elements(em.admitted_merchants) AS m
        WHERE m->>'pubkey' = mb.merchant_pubkey
          AND m->>'handoff' = mb.handoff_mode
          AND COALESCE(m->>'pickup_label', '') = COALESCE(mb.pickup_label, '')
    ) AS matches
) pickup
WHERE em.status = 'open'
  AND em.policy_status = 'allowed'
  AND mb.merchant_pubkey = ANY(em.admitted_pubkeys);
