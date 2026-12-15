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
