package reconcile

import (
	"context"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

func (r *Reconciler) ReconcileShippingOption(ctx context.Context, ev nostr.Event, originRelay string) error {
	so, err := domain.ParseShippingOption(ev)
	if err != nil {
		return err
	}
	if r.IsTombstoned(ctx, so.Pubkey, so.EventID, so.Coordinate, so.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		so.Pubkey, r.cfg.FreeTierListingCap)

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
		        EXISTS (SELECT 1 FROM public.shipping_options s WHERE s.pubkey = p.pubkey)
		        OR cardinality(p.supported_fulfillment) > 0
		    ),
		    service_areas = COALESCE((
		        SELECT array_agg(DISTINCT area ORDER BY area)
		        FROM (
		            SELECT unnest(p.service_areas) AS area
		            UNION
		            SELECT unnest(s.countries) AS area
		            FROM public.shipping_options s
		            WHERE s.pubkey = p.pubkey
		        ) combined
		        WHERE area <> ''
		    ), '{}'::text[]),
		    readiness_score = LEAST(1.0,
		        (CASE WHEN p.has_complete_profile THEN 0.4 ELSE 0.0 END) +
		        (CASE WHEN p.has_valid_lud16 THEN 0.3 ELSE 0.0 END) +
		        (CASE WHEN EXISTS (SELECT 1 FROM public.shipping_options s WHERE s.pubkey = p.pubkey) OR cardinality(p.supported_fulfillment) > 0 THEN 0.3 ELSE 0.0 END)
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
		            WHERE so.service <> 'pickup' AND cardinality(so.countries) = 0
		        ) THEN ARRAY['*']::text[]
		        ELSE COALESCE(
		            (SELECT array_agg(DISTINCT c ORDER BY c)
		             FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ml.shipping_option_refs) = 'array' THEN ml.shipping_option_refs ELSE '[]'::jsonb END) AS ref
		             JOIN public.shipping_options so ON so.coordinate = (ref->>'coordinate')
		             CROSS JOIN LATERAL unnest(so.countries) AS c),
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

func (r *Reconciler) ReconcileListing(ctx context.Context, ev nostr.Event, originRelay string) error {
	pl, err := domain.ParseProductListing(ev)
	if err != nil {
		return err
	}
	if r.IsTombstoned(ctx, pl.Pubkey, pl.EventID, pl.Coordinate, pl.CreatedAt) {
		return nil
	}

	_, _ = r.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		pl.Pubkey, r.cfg.FreeTierListingCap)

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
		var matchedOptions int
		var hasUnrestrictedDelivery bool
		rows, qErr := r.db.Query(ctx, `
			SELECT service, countries, regions
			FROM public.shipping_options
			WHERE coordinate = ANY($1)`, coords)
		if qErr == nil {
			for rows.Next() {
				var svc string
				var cs, rs []string
				if rows.Scan(&svc, &cs, &rs) == nil {
					matchedOptions++
					if svc == "pickup" {
						supportsPickup = true
					} else if len(cs) == 0 {
						hasUnrestrictedDelivery = true
					}
					for _, c := range cs {
						shipCountries = appendUnique(shipCountries, c)
					}
					for _, rg := range rs {
						shipRegions = appendUnique(shipRegions, rg)
					}
				}
			}
			rows.Close()
		}
		if hasUnrestrictedDelivery {
			shipCountries = []string{"*"}
		} else if matchedOptions == 0 {
			// Distinguish unresolved/deleted shipping_option references from unrestricted worldwide delivery
			shipCountries = []string{"__NONE__"}
		} else if len(shipCountries) == 0 && supportsPickup {
			// Countryless pickup-only option: leave shippable_countries empty (same as location-based pickup
			// listings) rather than snapshotting mutable profile service_areas or emitting '*'.
			shipCountries = nil
		}

		hasSizeOrWeight := pl.WeightValue != nil || strings.TrimSpace(pl.Dimensions) != ""
		hasResolvedShippingOrLocation := strings.TrimSpace(pl.Location) != "" || matchedOptions > 0
		hasValidFulfillment = hasSizeOrWeight && hasResolvedShippingOrLocation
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

	_, err = r.db.Exec(ctx, `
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
