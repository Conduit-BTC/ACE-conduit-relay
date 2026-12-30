package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/jackc/pgx/v5"
)

func (r *Reconciler) ReconcileShippingOption(ctx context.Context, ev nostr.Event, originRelay string) error {
	so, err := domain.ParseShippingOption(ev)
	if err != nil {
		return err
	}
	if r.IsTombstoned(ctx, so.Pubkey, so.EventID, so.Coordinate, so.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey) VALUES ($1) ON CONFLICT DO NOTHING`,
		so.Pubkey)

	rawJSON := marshalJSONStr(ev)
	constraintsJSON := marshalJSONStr(so.Constraints)

	_, err = r.db.Exec(ctx, `
		INSERT INTO public.shipping_options (
			coordinate, event_id, pubkey, d_tag, title, description, service,
			base_price_amount, base_price_currency, carrier, countries, regions,
			duration_min, duration_max, duration_unit, pickup_location, geohash,
			constraints_json, origin_relay, event_created_at, raw_event
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17,
			$18, $19, $20, $21
		)
		ON CONFLICT (pubkey, d_tag) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			title = EXCLUDED.title,
			description = EXCLUDED.description,
			service = EXCLUDED.service,
			base_price_amount = EXCLUDED.base_price_amount,
			base_price_currency = EXCLUDED.base_price_currency,
			carrier = EXCLUDED.carrier,
			countries = EXCLUDED.countries,
			regions = EXCLUDED.regions,
			duration_min = EXCLUDED.duration_min,
			duration_max = EXCLUDED.duration_max,
			duration_unit = EXCLUDED.duration_unit,
			pickup_location = EXCLUDED.pickup_location,
			geohash = EXCLUDED.geohash,
			constraints_json = EXCLUDED.constraints_json,
			origin_relay = EXCLUDED.origin_relay,
			event_created_at = EXCLUDED.event_created_at,
			raw_event = EXCLUDED.raw_event,
			updated_at = NOW()
		WHERE EXCLUDED.event_created_at > public.shipping_options.event_created_at
		   OR (EXCLUDED.event_created_at = public.shipping_options.event_created_at AND EXCLUDED.event_id < public.shipping_options.event_id)`,
		so.Coordinate, so.EventID, so.Pubkey, so.DTag, so.Title, so.Description, so.Service,
		so.BasePriceAmount, so.BasePriceCurrency, so.Carrier, nonNilSlice(so.Countries), nonNilSlice(so.Regions),
		so.DurationMin, so.DurationMax, nullableStr(so.DurationUnit), so.PickupLocation, so.Geohash,
		constraintsJSON, originRelay, so.CreatedAt, rawJSON,
	)
	if err != nil {
		return err
	}

	// Mark merchant profile as having published shipping/pickup policies and backfill dependent physical listings
	r.refreshMerchantShippingDerivedState(ctx, so.Pubkey)

	return nil
}

func (r *Reconciler) refreshMerchantShippingDerivedState(ctx context.Context, merchantPubkey string) {
	if r == nil || r.db == nil || merchantPubkey == "" {
		return
	}
	_, _ = r.db.Exec(ctx, `
		UPDATE public.profiles p
		SET has_shipping_or_pickup = (
		        EXISTS (
		            SELECT 1 FROM public.shipping_options s
		            WHERE s.pubkey = p.pubkey
		              AND (s.service = 'pickup' OR COALESCE(s.constraints_json->>'destination_scope', '') <> 'unresolved')
		        )
		        OR cardinality(p.supported_fulfillment) > 0
		    ),
		    service_areas = COALESCE((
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
		    ), '{}'::text[]),
		    readiness_score = LEAST(1.0,
		        (CASE WHEN p.has_complete_profile THEN 0.4 ELSE 0.0 END) +
		        (CASE WHEN p.has_valid_lud16 THEN 0.3 ELSE 0.0 END) +
		        (CASE WHEN EXISTS (
		            SELECT 1 FROM public.shipping_options s
		            WHERE s.pubkey = p.pubkey
		              AND (s.service = 'pickup' OR COALESCE(s.constraints_json->>'destination_scope', '') <> 'unresolved')
		        ) OR cardinality(p.supported_fulfillment) > 0 THEN 0.3 ELSE 0.0 END)
		    )
		WHERE p.pubkey = $1`, merchantPubkey)

	_, _ = r.db.Exec(ctx, `
		UPDATE public.marketplace_listings ml
		SET shippable_countries = CASE
		        WHEN NOT EXISTS (
		            SELECT 1
		            FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		            JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		        ) THEN ARRAY['__NONE__']::text[]
		        WHEN EXISTS (
		            SELECT 1
		            FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		            JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		            WHERE so.service <> 'pickup'
		              AND (
		                  so.constraints_json->>'destination_scope' = 'worldwide'
		                  OR (
		                      cardinality(so.countries) = 0
		                      AND NOT EXISTS (SELECT 1 FROM unnest(so.regions) AS rg WHERE upper(btrim(rg)) ~ '^[A-Z]{2}-[A-Z0-9-]+$')
		                      AND COALESCE(so.constraints_json->>'pricing_mode', '') <> 'calculated'
		                      AND NOT (so.constraints_json ? 'conduit_shipping_policy')
		                  )
		              )
		        ) THEN ARRAY['*']::text[]
		        WHEN EXISTS (
		            SELECT 1
		            FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		            JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		            WHERE so.service <> 'pickup'
		              AND so.constraints_json->>'destination_scope' = 'international_only'
		        ) THEN COALESCE(
		            (
		                SELECT CASE
		                    WHEN count(*) = 0 THEN ARRAY['*']::text[]
		                    ELSE ARRAY['*']::text[] || array_agg('!' || excl.orig ORDER BY excl.orig)
		                END
		                FROM (
		                    SELECT DISTINCT upper(btrim(so_intl.constraints_json->>'origin_country')) AS orig
		                    FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref_i
		                    JOIN public.shipping_options so_intl ON so_intl.coordinate = (ref_i->>'coordinate')
		                    WHERE so_intl.service <> 'pickup'
		                      AND so_intl.constraints_json->>'destination_scope' = 'international_only'
		                      AND COALESCE(btrim(so_intl.constraints_json->>'origin_country'), '') <> ''
		                      AND NOT EXISTS (
		                          SELECT 1
		                          FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref_o
		                          JOIN public.shipping_options so_other ON so_other.coordinate = (ref_o->>'coordinate')
		                          WHERE so_other.service <> 'pickup'
		                            AND so_other.constraints_json->>'destination_scope' = 'international_only'
		                            AND upper(btrim(COALESCE(so_other.constraints_json->>'origin_country', ''))) <> upper(btrim(so_intl.constraints_json->>'origin_country'))
		                      )
		                      AND NOT EXISTS (
		                          SELECT 1
		                          FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref_c
		                          JOIN public.shipping_options so_cov ON so_cov.coordinate = (ref_c->>'coordinate')
		                          WHERE COALESCE(so_cov.constraints_json->>'destination_scope', '') <> 'international_only'
		                            AND (
		                                upper(btrim(so_intl.constraints_json->>'origin_country')) = ANY(so_cov.countries)
		                                OR EXISTS (
		                                    SELECT 1 FROM unnest(so_cov.regions) AS rg
		                                    WHERE upper(btrim(rg)) ~ '^[A-Z]{2}-[A-Z0-9-]+$'
		                                      AND split_part(upper(btrim(rg)), '-', 1) = upper(btrim(so_intl.constraints_json->>'origin_country'))
		                                )
		                            )
		                      )
		                ) AS excl
		            ),
		            ARRAY['*']::text[]
		        )
		        ELSE COALESCE(
		            (SELECT array_agg(DISTINCT cov_c ORDER BY cov_c)
		             FROM (
		                 SELECT c AS cov_c
		                 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		                 JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		                 CROSS JOIN LATERAL unnest(so.countries) AS c
		                 UNION
		                 SELECT split_part(upper(btrim(rg)), '-', 1) AS cov_c
		                 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		                 JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		                 CROSS JOIN LATERAL unnest(so.regions) AS rg
		                 WHERE upper(btrim(rg)) ~ '^[A-Z]{2}-[A-Z0-9-]+$'
		             ) AS derived_countries),
		            CASE
		                WHEN EXISTS (
		                    SELECT 1
		                    FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		                    JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		                    WHERE so.service = 'pickup'
		                ) THEN '{}'::text[]
		                ELSE ARRAY['__NONE__']::text[]
		            END
		        )
		    END,
		    shippable_regions = COALESCE((
		        SELECT array_agg(DISTINCT rg ORDER BY rg)
		        FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		        JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		        CROSS JOIN LATERAL unnest(so.regions) AS rg
		    ), '{}'::text[]),
		    supports_pickup = EXISTS (
		        SELECT 1
		        FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		        JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		        WHERE so.service = 'pickup'
		    ),
		    has_valid_fulfillment = (
		        (ml.weight_value IS NOT NULL OR COALESCE(btrim(ml.dimensions), '') <> '')
		        AND (
		            COALESCE(btrim(ml.location), '') <> ''
		            OR EXISTS (
		                SELECT 1
		                FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		                JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		                WHERE so.service = 'pickup'
		                   OR COALESCE(so.constraints_json->>'destination_scope', '') <> 'unresolved'
		            )
		        )
		    ),
		    readiness_score = LEAST(1.0,
		        0.25 +
		        (CASE WHEN ml.has_images THEN 0.30 ELSE 0.0 END) +
		        (CASE WHEN ml.has_valid_variants THEN 0.15 ELSE 0.0 END) +
		        (CASE WHEN (
		            (ml.weight_value IS NOT NULL OR COALESCE(btrim(ml.dimensions), '') <> '')
		            AND (
		                COALESCE(btrim(ml.location), '') <> ''
		                OR EXISTS (
		                    SELECT 1
		                    FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		                    JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		                    WHERE so.service = 'pickup'
		                       OR COALESCE(so.constraints_json->>'destination_scope', '') <> 'unresolved'
		                )
		            )
		        ) THEN 0.30 ELSE 0.0 END)
		    )
		WHERE ml.pubkey = $1
		  AND ml.product_format = 'physical'
		  AND CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array'
		           THEN jsonb_array_length(ml.shipping_option_refs) > 0
		           ELSE FALSE END`, merchantPubkey)
}

type resolvedShippingOptionRow struct {
	service     string
	countries   []string
	regions     []string
	constraints []byte
}

func resolveListingShippableDestinations(options []resolvedShippingOptionRow) ([]string, []string, bool) {
	if len(options) == 0 {
		return []string{"__NONE__"}, nil, false
	}
	var shipCountries, shipRegions []string
	var supportsPickup, hasUnrestrictedDelivery bool
	deliveryCovered := make(map[string]struct{})
	var intlExcludedOrigins []string

	for _, opt := range options {
		for _, rg := range opt.regions {
			shipRegions = appendUnique(shipRegions, rg)
		}
		var optCountries []string
		for _, c := range opt.countries {
			cc := strings.ToUpper(strings.TrimSpace(c))
			if cc != "" {
				optCountries = appendUnique(optCountries, cc)
				shipCountries = appendUnique(shipCountries, cc)
			}
		}
		for _, rg := range opt.regions {
			if cc := domain.CountryFromISORegion(rg); cc != "" {
				optCountries = appendUnique(optCountries, cc)
				shipCountries = appendUnique(shipCountries, cc)
			}
		}

		if opt.service == "pickup" {
			supportsPickup = true
			for _, cc := range optCountries {
				deliveryCovered[cc] = struct{}{}
			}
			continue
		}

		var constraints map[string]any
		if len(opt.constraints) > 0 {
			_ = json.Unmarshal(opt.constraints, &constraints)
		}
		destScope, _ := constraints["destination_scope"].(string)
		pricingMode, _ := constraints["pricing_mode"].(string)
		originCountry, _ := constraints["origin_country"].(string)
		originCountry = strings.ToUpper(strings.TrimSpace(originCountry))
		_, hasPolicy := constraints["conduit_shipping_policy"]
		isCalculatedPolicy := pricingMode == "calculated" || hasPolicy

		switch {
		case destScope == "worldwide" || (!isCalculatedPolicy && len(optCountries) == 0):
			hasUnrestrictedDelivery = true
		case destScope == "international_only":
			if originCountry == "" {
				hasUnrestrictedDelivery = true
			} else {
				intlExcludedOrigins = append(intlExcludedOrigins, originCountry)
			}
		default:
			for _, cc := range optCountries {
				deliveryCovered[cc] = struct{}{}
			}
		}
	}

	if hasUnrestrictedDelivery {
		return []string{"*"}, shipRegions, supportsPickup
	}
	if len(intlExcludedOrigins) > 0 {
		// An international_only option covers all countries except its origin_country.
		// An origin remains excluded only if EVERY international_only option excludes it
		// AND no other delivery option explicitly covers it.
		candidateOrig := intlExcludedOrigins[0]
		allSameOrigin := true
		for _, orig := range intlExcludedOrigins[1:] {
			if orig != candidateOrig {
				allSameOrigin = false
				break
			}
		}
		if !allSameOrigin {
			return []string{"*"}, shipRegions, supportsPickup
		}
		if _, coveredElsewhere := deliveryCovered[candidateOrig]; coveredElsewhere {
			return []string{"*"}, shipRegions, supportsPickup
		}
		return []string{"*", "!" + candidateOrig}, shipRegions, supportsPickup
	}
	if len(shipCountries) == 0 {
		if supportsPickup {
			return nil, shipRegions, true
		}
		return []string{"__NONE__"}, shipRegions, false
	}
	return shipCountries, shipRegions, supportsPickup
}

func hasUsableFulfillmentCoverage(location string, shipCountries []string, supportsPickup bool) bool {
	if strings.TrimSpace(location) != "" || supportsPickup {
		return true
	}
	return len(shipCountries) > 0 && shipCountries[0] != "__NONE__"
}

func (r *Reconciler) ReconcileListing(ctx context.Context, ev nostr.Event, originRelay string) error {
	if r.IsEventTombstoned(ctx, ev) {
		return nil
	}
	return pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		return r.reconcileListing(ctx, tx, ev, originRelay)
	})
}

var ErrListingCap = errors.New("blocked: active listing cap reached; upgrade via /api/v1/subscriptions/upgrade or ContextVM")

// Lock the author's profile before counting. Under READ COMMITTED the second
// statement sees the previous publisher's changes after waiting for the lock.
// Paid direct and Managed grants (private.active_grants) bypass Conduit WoT;
// ungranted keys only receive the Journeyman cap when eligible in Conduit WoT
// (including on remote Brainstorm imports).
func (r *Reconciler) checkListingQuota(ctx context.Context, tx pgx.Tx, pl *domain.ParsedProductListing) error {
	var wotScore float64
	var policyStatus, role string
	if err := tx.QueryRow(ctx, `SELECT wot_score, policy_status, role FROM public.profiles WHERE pubkey=$1 FOR NO KEY UPDATE`, pl.Pubkey).
		Scan(&wotScore, &policyStatus, &role); err != nil {
		return err
	}
	fallbackCap := 0
	if policyStatus != "blocked" && (role == "admin" || wotScore >= r.cfg.MinPublishWoT) {
		fallbackCap = r.cfg.JourneymanTierListingCap
	}
	var count, limit int
	var alreadyActive bool
	err := tx.QueryRow(ctx, `SELECT count(*),COALESCE(bool_or(d_tag=$2),false),
    COALESCE((SELECT active_listing_cap FROM private.active_grants WHERE pubkey=$1),$3::integer)
    FROM public.marketplace_listings WHERE pubkey=$1 AND status='active'`,
		pl.Pubkey, pl.DTag, fallbackCap).Scan(&count, &alreadyActive, &limit)
	if err != nil {
		return err
	}
	if !alreadyActive && count >= limit {
		return ErrListingCap
	}
	return nil
}

func (r *Reconciler) reconcileListing(ctx context.Context, tx pgx.Tx, ev nostr.Event, originRelay string) error {
	pl, err := domain.ParseProductListing(ev)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO public.profiles (pubkey) VALUES ($1) ON CONFLICT DO NOTHING`,
		pl.Pubkey)
	if err != nil {
		return err
	}

	if pl.Status == "active" {
		if err := r.checkListingQuota(ctx, tx, pl); err != nil {
			return err
		}
	}

	// Resolve shippable countries & pickup support from referenced kind:30406 shipping options
	var shipCountries, shipRegions []string
	var supportsPickup bool
	hasValidFulfillment := pl.HasValidFulfillment

	if pl.ProductFormat == "digital" {
		shipCountries = []string{"*"}
	} else if len(pl.ShippingRefs) > 0 {
		coords := make([]string, 0, len(pl.ShippingRefs))
		for _, ref := range pl.ShippingRefs {
			coords = append(coords, ref.Coordinate)
		}
		var matched []resolvedShippingOptionRow
		rows, qErr := tx.Query(ctx, `
			SELECT service, countries, regions, COALESCE(constraints_json, '{}'::jsonb)
			FROM public.shipping_options
			WHERE coordinate = ANY($1)`, coords)
		if qErr != nil {
			return qErr
		}
		for rows.Next() {
			var row resolvedShippingOptionRow
			if err := rows.Scan(&row.service, &row.countries, &row.regions, &row.constraints); err != nil {
				rows.Close()
				return err
			}
			matched = append(matched, row)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		shipCountries, shipRegions, supportsPickup = resolveListingShippableDestinations(matched)

		hasSizeOrWeight := pl.WeightValue != nil || strings.TrimSpace(pl.Dimensions) != ""
		hasValidFulfillment = hasSizeOrWeight && hasUsableFulfillmentCoverage(pl.Location, shipCountries, supportsPickup)
	}

	readinessScore := 0.25
	if pl.HasImages {
		readinessScore += 0.30
	}
	if pl.HasValidVariants {
		readinessScore += 0.15
	}
	if hasValidFulfillment {
		readinessScore += 0.30
	}
	if readinessScore > 1.0 {
		readinessScore = 1.0
	}

	imgs := pl.Images
	if imgs == nil {
		imgs = []domain.ProductImage{}
	}
	shipRefs := pl.ShippingRefs
	if shipRefs == nil {
		shipRefs = []domain.ShippingRef{}
	}
	rawJSON := marshalJSONStr(ev)
	imagesJSON := marshalJSONStr(imgs)
	specsJSON := marshalJSONStr(pl.Specs)
	shipRefsJSON := marshalJSONStr(shipRefs)
	policyStatus, policyReason := r.evaluatePolicy(pl.Title, pl.Summary, pl.Content)

	_, err = tx.Exec(ctx, `
		INSERT INTO public.marketplace_listings (
			coordinate, event_id, pubkey, d_tag, title, summary, content,
			product_type, product_format, parent_coordinate, collection_coordinates,
			visibility, status, stock, price_amount, price_currency, price_frequency,
			images, image_urls, specs, weight_value, weight_unit, dimensions,
			location, geohash, categories, shipping_option_refs,
			shippable_countries, shippable_regions, supports_pickup,
			has_images, has_valid_variants, has_valid_fulfillment, readiness_score,
			policy_status, policy_reason, origin_relay, reconciled_at, event_created_at, raw_event
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14, $15, $16, $17,
			$18, $19, $20, $21, $22, $23,
			$24, $25, $26, $27,
			$28, $29, $30,
			$31, $32, $33, $34,
			$35, $36, $37, NOW(), $38, $39
		)
		ON CONFLICT (pubkey, d_tag) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			title = EXCLUDED.title,
			summary = EXCLUDED.summary,
			content = EXCLUDED.content,
			product_type = EXCLUDED.product_type,
			product_format = EXCLUDED.product_format,
			parent_coordinate = EXCLUDED.parent_coordinate,
			collection_coordinates = EXCLUDED.collection_coordinates,
			visibility = EXCLUDED.visibility,
			status = EXCLUDED.status,
			stock = EXCLUDED.stock,
			price_amount = EXCLUDED.price_amount,
			price_currency = EXCLUDED.price_currency,
			price_frequency = EXCLUDED.price_frequency,
			images = EXCLUDED.images,
			image_urls = EXCLUDED.image_urls,
			specs = EXCLUDED.specs,
			weight_value = EXCLUDED.weight_value,
			weight_unit = EXCLUDED.weight_unit,
			dimensions = EXCLUDED.dimensions,
			location = EXCLUDED.location,
			geohash = EXCLUDED.geohash,
			categories = EXCLUDED.categories,
			shipping_option_refs = EXCLUDED.shipping_option_refs,
			shippable_countries = EXCLUDED.shippable_countries,
			shippable_regions = EXCLUDED.shippable_regions,
			supports_pickup = EXCLUDED.supports_pickup,
			has_images = EXCLUDED.has_images,
			has_valid_variants = EXCLUDED.has_valid_variants,
			has_valid_fulfillment = EXCLUDED.has_valid_fulfillment,
			readiness_score = EXCLUDED.readiness_score,
			policy_status = CASE WHEN public.marketplace_listings.policy_status = 'blocked' THEN 'blocked' ELSE EXCLUDED.policy_status END,
			policy_reason = COALESCE(public.marketplace_listings.policy_reason, EXCLUDED.policy_reason),
			origin_relay = EXCLUDED.origin_relay,
			reconciled_at = NOW(),
			event_created_at = EXCLUDED.event_created_at,
			raw_event = EXCLUDED.raw_event
		WHERE EXCLUDED.event_created_at > public.marketplace_listings.event_created_at
		   OR (EXCLUDED.event_created_at = public.marketplace_listings.event_created_at AND EXCLUDED.event_id < public.marketplace_listings.event_id)`,
		pl.Coordinate, pl.EventID, pl.Pubkey, pl.DTag, pl.Title, nullableStr(pl.Summary), pl.Content,
		pl.ProductType, pl.ProductFormat, nullableStr(pl.ParentCoordinate), nonNilSlice(pl.CollectionCoordinates),
		pl.Visibility, pl.Status, pl.Stock, pl.PriceAmount, pl.PriceCurrency, nullableStr(pl.PriceFrequency),
		imagesJSON, nonNilSlice(pl.ImageURLs), specsJSON, pl.WeightValue, nullableStr(pl.WeightUnit), nullableStr(pl.Dimensions),
		nullableStr(pl.Location), nullableStr(pl.Geohash), nonNilSlice(pl.Categories), shipRefsJSON,
		nonNilSlice(shipCountries), nonNilSlice(shipRegions), supportsPickup,
		pl.HasImages, pl.HasValidVariants, hasValidFulfillment, readinessScore,
		policyStatus, policyReason, originRelay, pl.CreatedAt, rawJSON,
	)
	return err
}
