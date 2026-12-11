package brainstorm

import (
	"strings"
	"testing"
)

func TestBuildBrainstormNIP50Query(t *testing.T) {
	obs := "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	q := BuildBrainstormNIP50Query("coffee beans", obs)
	if !strings.Contains(q, "coffee beans") || !strings.Contains(q, "observer:"+obs) || !strings.Contains(q, "sort:rank") {
		t.Fatalf("unexpected NIP-50 query: %s", q)
	}

	// Waived observer with include:spam must not inject observer:<hex>
	qSpam := BuildBrainstormNIP50Query("coffee include:spam", obs)
	if strings.Contains(qSpam, "observer:") {
		t.Fatalf("include:spam must waive observer injection: %s", qSpam)
	}
}

func TestHashSearchQueryDeterministic(t *testing.T) {
	h1 := HashSearchQuery(SearchRequest{Scope: "products", Query: " Stoneware ", Country: "us", ObserverPubkey: "ABC", Limit: 20})
	h2 := HashSearchQuery(SearchRequest{Scope: "PRODUCTS", Query: "stoneware", Country: "US", ObserverPubkey: "abc", Limit: 20})
	if h1 != h2 {
		t.Fatalf("expected case/whitespace-normalized hashes to match: %s vs %s", h1, h2)
	}

	hRegionTX := HashSearchQuery(SearchRequest{Scope: "products", Query: "stoneware", Country: "US", Region: "US-TX", ObserverPubkey: "abc", Limit: 20})
	if h1 == hRegionTX {
		t.Fatalf("expected distinct Region filter to produce distinct cache hash")
	}
}
