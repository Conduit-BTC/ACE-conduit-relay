package db

import "fmt"

// EligibleListingWhereSQL returns the canonical SQL WHERE predicate requiring an active,
// visible, policy-allowed marketplace listing (`ml`) from a policy-allowed merchant (`p`)
// meeting the minimum WoT floor (`wotParam`, e.g. "$1") and shopper country (`countryParam`, e.g. "$2").
func EligibleListingWhereSQL(wotParam, countryParam string) string {
	return fmt.Sprintf(`ml.status = 'active'
		  AND ml.visibility <> 'hidden'
		  AND ml.policy_status = 'allowed'
		  AND p.policy_status = 'allowed'
		  AND p.wot_score >= %s
		  AND (%s = '' OR (
		      NOT (('!' || %s) = ANY(ml.shippable_countries))
		      AND ('*' = ANY(ml.shippable_countries) OR %s = ANY(ml.shippable_countries) OR cardinality(ml.shippable_countries) = 0)
		  ))`,
		wotParam, countryParam, countryParam, countryParam)
}

// EligibleMerchantCountrySQL returns the SQL predicate determining whether merchant profile `p`
// serves shopper `countryParam` (e.g. "$2"), accounting for active listing coverage (including
// worldwide and international_only policies), published shipping_options scope, and separately
// profile-declared service areas (`declared_service_areas`, never shipping-derived countries).
func EligibleMerchantCountrySQL(countryParam string) string {
	return fmt.Sprintf(`(%s = ''
		  OR EXISTS (
		      SELECT 1 FROM public.marketplace_listings ml_cov
		      WHERE ml_cov.pubkey = p.pubkey
		        AND ml_cov.status = 'active'
		        AND ml_cov.visibility <> 'hidden'
		        AND ml_cov.policy_status = 'allowed'
		        AND NOT (('!' || %s) = ANY(ml_cov.shippable_countries))
		        AND ('*' = ANY(ml_cov.shippable_countries) OR %s = ANY(ml_cov.shippable_countries) OR cardinality(ml_cov.shippable_countries) = 0)
		  )
		  OR EXISTS (
		      SELECT 1 FROM public.shipping_options so_m
		      WHERE so_m.pubkey = p.pubkey
		        AND CASE
		            WHEN so_m.service <> 'pickup' AND so_m.constraints_json->>'destination_scope' = 'worldwide' THEN TRUE
		            WHEN so_m.service <> 'pickup' AND so_m.constraints_json->>'destination_scope' = 'international_only' THEN
		                upper(btrim(COALESCE(so_m.constraints_json->>'origin_country', ''))) <> %s
		            WHEN so_m.service <> 'pickup' AND so_m.constraints_json->>'destination_scope' = 'unresolved' THEN FALSE
		            ELSE (
		                %s = ANY(so_m.countries)
		                OR EXISTS (
		                    SELECT 1 FROM unnest(so_m.regions) AS rg
		                    WHERE upper(btrim(rg)) ~ '^[A-Z]{2}-[A-Z0-9-]+$'
		                      AND split_part(upper(btrim(rg)), '-', 1) = %s
		                )
		                OR (
		                    so_m.service <> 'pickup'
		                    AND cardinality(so_m.countries) = 0
		                    AND NOT EXISTS (SELECT 1 FROM unnest(so_m.regions) AS rg WHERE upper(btrim(rg)) ~ '^[A-Z]{2}-[A-Z0-9-]+$')
		                    AND COALESCE(so_m.constraints_json->>'pricing_mode', '') <> 'calculated'
		                    AND NOT (so_m.constraints_json ? 'conduit_shipping_policy')
		                )
		            )
		        END
		  )
		  OR EXISTS (
		      SELECT 1 FROM unnest(p.declared_service_areas) AS area
		      WHERE area = '*'
		         OR upper(btrim(area)) = %s
		         OR (upper(btrim(area)) ~ '^[A-Z]{2}-[A-Z0-9-]+$' AND split_part(upper(btrim(area)), '-', 1) = %s)
		  )
		  OR (
		      cardinality(p.declared_service_areas) = 0
		      AND NOT EXISTS (
		          SELECT 1 FROM public.marketplace_listings ml_any
		          WHERE ml_any.pubkey = p.pubkey
		            AND ml_any.status = 'active'
		            AND ml_any.visibility <> 'hidden'
		            AND ml_any.policy_status = 'allowed'
		      )
		      AND NOT EXISTS (
		          SELECT 1 FROM public.shipping_options so_any
		          WHERE so_any.pubkey = p.pubkey
		            AND (so_any.service = 'pickup' OR COALESCE(so_any.constraints_json->>'destination_scope', '') <> 'unresolved')
		      )
		  ))`,
		countryParam, countryParam, countryParam, countryParam, countryParam, countryParam, countryParam, countryParam)
}
