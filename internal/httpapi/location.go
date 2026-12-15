package httpapi

import (
	"net/http"
	"strings"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

type ShopperLocation struct {
	Country string `json:"country,omitempty"` // ISO 3166-1 alpha-2 (e.g., "US", "CA")
	Region  string `json:"region,omitempty"`  // ISO 3166-2 (e.g., "US-TX", "CA-ON")
	Source  string `json:"source"`            // "query", "header", "edge_ip", "none"
}

// ResolveShopperLocation determines where the shopper is browsing from using explicit page settings
// first, falling back to edge geo-IP headers (Cloudflare CF-IPCountry, Vercel, Fly-Region, etc.).
func ResolveShopperLocation(r *http.Request) ShopperLocation {
	qCountry := sanitizeISO(r.URL.Query().Get("country"))
	qRegion := sanitizeISO(r.URL.Query().Get("region"))
	if qCountry == "" && qRegion != "" {
		qCountry = domain.CountryFromISORegion(qRegion)
	}
	if qCountry != "" {
		return ShopperLocation{Country: qCountry, Region: qRegion, Source: "query"}
	}

	hCountry := sanitizeISO(r.Header.Get("X-Shopper-Country"))
	hRegion := sanitizeISO(r.Header.Get("X-Shopper-Region"))
	if hCountry == "" && hRegion != "" {
		hCountry = domain.CountryFromISORegion(hRegion)
	}
	if hCountry != "" {
		return ShopperLocation{Country: hCountry, Region: hRegion, Source: "header"}
	}

	for _, hdr := range []string{"CF-IPCountry", "X-Vercel-IP-Country", "X-Country-Code"} {
		if cc := sanitizeISO(r.Header.Get(hdr)); cc != "" && cc != "XX" && cc != "T1" {
			return ShopperLocation{Country: cc, Source: "edge_ip"}
		}
	}

	return ShopperLocation{Source: "none"}
}

func sanitizeISO(v string) string {
	v = strings.ToUpper(strings.TrimSpace(v))
	if len(v) < 2 || len(v) > 8 {
		return ""
	}
	for _, ch := range v {
		if !((ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-') {
			return ""
		}
	}
	return v
}
