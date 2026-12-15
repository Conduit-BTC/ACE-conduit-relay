package db

import (
	"context"
	"strings"
	"testing"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
)

func TestNewPoolValidation(t *testing.T) {
	if _, err := NewPool(context.Background(), &config.Config{}); err == nil {
		t.Fatalf("expected error when DATABASE_URL is empty")
	}
	if _, err := NewPool(context.Background(), &config.Config{DatabaseURL: "://not-a-valid-url"}); err == nil {
		t.Fatalf("expected error when DATABASE_URL is malformed")
	}
}

func TestEligibleListingWhereSQL(t *testing.T) {
	sql := EligibleListingWhereSQL("$1", "$4")
	required := []string{
		"ml.status = 'active'",
		"ml.visibility <> 'hidden'",
		"ml.policy_status = 'allowed'",
		"p.policy_status = 'allowed'",
		"p.wot_score >= $1",
		"$4 = ''",
		"NOT (('!' || $4) = ANY(ml.shippable_countries))",
		"'*' = ANY(ml.shippable_countries)",
		"$4 = ANY(ml.shippable_countries)",
		"cardinality(ml.shippable_countries) = 0",
	}
	for _, frag := range required {
		if !strings.Contains(sql, frag) {
			t.Errorf("EligibleListingWhereSQL missing expected clause %q in:\n%s", frag, sql)
		}
	}

	merchSQL := EligibleMerchantCountrySQL("$2")
	for _, frag := range []string{
		"$2 = ''",
		"destination_scope' = 'worldwide'",
		"destination_scope' = 'international_only'",
		"NOT (('!' || $2) = ANY(ml_cov.shippable_countries))",
		"unnest(p.declared_service_areas)",
	} {
		if !strings.Contains(merchSQL, frag) {
			t.Errorf("EligibleMerchantCountrySQL missing expected clause %q in:\n%s", frag, merchSQL)
		}
	}
}
