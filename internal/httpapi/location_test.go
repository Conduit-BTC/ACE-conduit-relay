package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolveShopperLocationPriority(t *testing.T) {
	// 1. Explicit query parameter wins over IP headers
	r1 := httptest.NewRequest(http.MethodGet, "/api/v1/feeds/search?country=ca&region=ca-on", nil)
	r1.Header.Set("CF-IPCountry", "US")
	loc1 := ResolveShopperLocation(r1)
	if loc1.Country != "CA" || loc1.Region != "CA-ON" || loc1.Source != "query" {
		t.Fatalf("unexpected location: %+v", loc1)
	}

	// 2. Edge IP fallback when query & app header absent
	r2 := httptest.NewRequest(http.MethodGet, "/api/v1/feeds/favorites", nil)
	r2.Header.Set("CF-IPCountry", "us")
	loc2 := ResolveShopperLocation(r2)
	if loc2.Country != "US" || loc2.Source != "edge_ip" {
		t.Fatalf("unexpected edge_ip fallback: %+v", loc2)
	}

	// 3. Region-only query derives ISO-3166-1 country prefix
	r3 := httptest.NewRequest(http.MethodGet, "/api/v1/feeds/favorites?region=us-tx", nil)
	loc3 := ResolveShopperLocation(r3)
	if loc3.Country != "US" || loc3.Region != "US-TX" || loc3.Source != "query" {
		t.Fatalf("expected region=us-tx to derive Country=US, got %+v", loc3)
	}
}
