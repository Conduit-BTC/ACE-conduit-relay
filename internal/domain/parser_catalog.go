package domain

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
)

type conduitShippingPolicyBand struct {
	MaxWeightGrams *float64 `json:"maxWeightGrams"`
	PriceMinor     *float64 `json:"priceMinor"`
}

type conduitShippingPolicyRule struct {
	Country   string                      `json:"country"`
	Countries []string                    `json:"countries"`
	Regions   []string                    `json:"regions"`
	Bands     []conduitShippingPolicyBand `json:"bands"`
	Enabled   *bool                       `json:"enabled"`
}

type conduitShippingPolicyFallback struct {
	Enabled    *bool                       `json:"enabled"`
	Bands      []conduitShippingPolicyBand `json:"bands"`
	PriceMinor *float64                    `json:"priceMinor"`
}

type conduitShippingPolicySection struct {
	Enabled   *bool                          `json:"enabled"`
	Worldwide bool                           `json:"worldwide"`
	Country   string                         `json:"country"`
	Countries []string                       `json:"countries"`
	Rules     []conduitShippingPolicyRule    `json:"rules"`
	Zones     []conduitShippingPolicyRule    `json:"zones"`
	Bands     []conduitShippingPolicyBand    `json:"bands"`
	Fallback  *conduitShippingPolicyFallback `json:"fallback"`
}

type conduitShippingPolicyPayload struct {
	Version       int                           `json:"version"`
	Title         string                        `json:"title"`
	OriginCountry string                        `json:"originCountry"`
	Currency      string                        `json:"currency"`
	Worldwide     bool                          `json:"worldwide"`
	Countries     []string                      `json:"countries"`
	Domestic      *conduitShippingPolicySection `json:"domestic"`
	International *conduitShippingPolicySection `json:"international"`
	Zones         []conduitShippingPolicyRule   `json:"zones"`
	Rules         []conduitShippingPolicyRule   `json:"rules"`
}

func boolEnabled(b *bool) bool {
	return b == nil || *b
}

// CountryFromISORegion extracts the 2-letter ISO-3166-1 country code from a valid
// ISO-3166-2 subdivision code (e.g. "US-TX" -> "US", "CA-ON" -> "CA").
func CountryFromISORegion(raw string) string {
	rg := strings.ToUpper(strings.TrimSpace(raw))
	idx := strings.IndexByte(rg, '-')
	if idx != 2 || len(rg) < 4 {
		return ""
	}
	if rg[0] < 'A' || rg[0] > 'Z' || rg[1] < 'A' || rg[1] > 'Z' {
		return ""
	}
	for i := 3; i < len(rg); i++ {
		ch := rg[i]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-') {
			return ""
		}
	}
	return rg[:2]
}

type policyDestinationsResult struct {
	countries            []string
	regions              []string
	explicitWorldwide    bool
	intlWildcard         bool
	originCountry        string
	originCoveredByRules bool
}

func extractConduitPolicyDestinations(policy conduitShippingPolicyPayload) policyDestinationsResult {
	var res policyDestinationsResult
	orig := strings.ToUpper(strings.TrimSpace(policy.OriginCountry))
	if len(orig) == 2 && orig[0] >= 'A' && orig[0] <= 'Z' && orig[1] >= 'A' && orig[1] <= 'Z' {
		res.originCountry = orig
	}

	seenC := make(map[string]struct{})
	seenR := make(map[string]struct{})
	addCountry := func(raw string, fromIntl bool) {
		c := strings.ToUpper(strings.TrimSpace(raw))
		if c == "" {
			return
		}
		if c == "*" || c == "WORLDWIDE" {
			if fromIntl {
				res.intlWildcard = true
			} else {
				res.explicitWorldwide = true
			}
			return
		}
		if res.originCountry != "" && c == res.originCountry {
			res.originCoveredByRules = true
		}
		if _, dup := seenC[c]; !dup {
			seenC[c] = struct{}{}
			res.countries = append(res.countries, c)
		}
	}
	addRegion := func(raw string, fromIntl bool) {
		rg := strings.ToUpper(strings.TrimSpace(raw))
		if rg == "" {
			return
		}
		if _, dup := seenR[rg]; !dup {
			seenR[rg] = struct{}{}
			res.regions = append(res.regions, rg)
		}
		if cc := CountryFromISORegion(rg); cc != "" {
			addCountry(cc, fromIntl)
		}
	}
	addRules := func(rules []conduitShippingPolicyRule, fromIntl bool) {
		for _, rule := range rules {
			if !boolEnabled(rule.Enabled) {
				continue
			}
			addCountry(rule.Country, fromIntl)
			for _, c := range rule.Countries {
				addCountry(c, fromIntl)
			}
			for _, rg := range rule.Regions {
				addRegion(rg, fromIntl)
			}
		}
	}
	addSection := func(sec *conduitShippingPolicySection, isIntl bool) {
		if sec == nil || !boolEnabled(sec.Enabled) {
			return
		}
		if sec.Worldwide {
			if isIntl {
				res.intlWildcard = true
			} else {
				res.explicitWorldwide = true
			}
		}
		if sec.Fallback != nil && boolEnabled(sec.Fallback.Enabled) && (len(sec.Fallback.Bands) > 0 || sec.Fallback.PriceMinor != nil) {
			if isIntl {
				res.intlWildcard = true
			} else if res.originCountry != "" {
				addCountry(res.originCountry, false)
			}
		}
		addCountry(sec.Country, isIntl)
		for _, c := range sec.Countries {
			addCountry(c, isIntl)
		}
		addRules(sec.Rules, isIntl)
		addRules(sec.Zones, isIntl)
		if !isIntl && len(sec.Bands) > 0 && res.originCountry != "" {
			addCountry(res.originCountry, false)
		}
	}

	if policy.Worldwide {
		res.explicitWorldwide = true
	}
	for _, c := range policy.Countries {
		addCountry(c, false)
	}
	addSection(policy.Domestic, false)
	addSection(policy.International, true)
	addRules(policy.Rules, false)
	addRules(policy.Zones, false)
	return res
}

func ParseShippingOption(ev nostr.Event) (*ParsedShippingOption, error) {
	if ev.Kind != KindShippingOption {
		return nil, fmt.Errorf("expected kind 30406, got %d", ev.Kind)
	}
	pk := ev.PubKey.Hex()
	out := &ParsedShippingOption{
		EventID:           ev.ID.Hex(),
		Pubkey:            pk,
		Description:       ev.Content,
		Service:           "standard",
		BasePriceCurrency: "USD",
		Constraints:       map[string]any{},
		CreatedAt:         int64(ev.CreatedAt),
	}

	var hasPrice, hasShippingPolicy, tagWorldwide, sawD bool
	var policyDest policyDestinationsResult
	seenCountries := make(map[string]struct{})
	seenRegions := make(map[string]struct{})
	addCountry := func(raw string) {
		cc := strings.ToUpper(strings.TrimSpace(raw))
		if cc == "" {
			return
		}
		if cc == "*" || cc == "WORLDWIDE" {
			tagWorldwide = true
			return
		}
		if _, dup := seenCountries[cc]; !dup {
			seenCountries[cc] = struct{}{}
			out.Countries = append(out.Countries, cc)
		}
	}
	addRegion := func(raw string) {
		rc := strings.ToUpper(strings.TrimSpace(raw))
		if rc == "" {
			return
		}
		if _, dup := seenRegions[rc]; !dup {
			seenRegions[rc] = struct{}{}
			out.Regions = append(out.Regions, rc)
		}
	}
	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "d":
			if !sawD {
				sawD = true
				out.DTag = tag[1]
			}
		case "title":
			out.Title = strings.TrimSpace(tag[1])
		case "price":
			v, err := parseFiniteNonNegFloat(tag[1], maxNumeric18_8)
			if err != nil {
				return nil, fmt.Errorf("invalid shipping price")
			}
			hasPrice = true
			out.BasePriceAmount = v
			if len(tag) >= 3 && strings.TrimSpace(tag[2]) != "" {
				out.BasePriceCurrency = strings.ToUpper(strings.TrimSpace(tag[2]))
			}
		case "service":
			svc := strings.ToLower(strings.TrimSpace(tag[1]))
			if svc == "standard" || svc == "express" || svc == "overnight" || svc == "pickup" {
				out.Service = svc
			}
		case "carrier":
			out.Carrier = tag[1]
		case "country":
			for _, c := range tag[1:] {
				addCountry(c)
			}
		case "region":
			for _, r := range tag[1:] {
				addRegion(r)
			}
		case "duration":
			if len(tag) >= 4 {
				minV, err1 := strconv.Atoi(strings.TrimSpace(tag[1]))
				maxV, err2 := strconv.Atoi(strings.TrimSpace(tag[2]))
				unit := strings.ToUpper(strings.TrimSpace(tag[3]))
				if err1 != nil || err2 != nil || minV < 0 || maxV < minV || (unit != "H" && unit != "D" && unit != "W") {
					return nil, fmt.Errorf("invalid shipping duration (expected non-negative min <= max and unit H|D|W)")
				}
				out.DurationMin = &minV
				out.DurationMax = &maxV
				out.DurationUnit = unit
			}
		case "location":
			out.PickupLocation = tag[1]
		case "g":
			out.Geohash = tag[1]
		case "conduit_shipping_policy":
			if len(tag) < 3 || strings.TrimSpace(tag[2]) == "" {
				return nil, fmt.Errorf("invalid conduit_shipping_policy tag")
			}
			var policyObj map[string]any
			if err := json.Unmarshal([]byte(tag[2]), &policyObj); err != nil || policyObj == nil {
				return nil, fmt.Errorf("invalid conduit_shipping_policy payload")
			}
			var typedPolicy conduitShippingPolicyPayload
			if err := json.Unmarshal([]byte(tag[2]), &typedPolicy); err != nil {
				return nil, fmt.Errorf("invalid conduit_shipping_policy schema")
			}
			hasShippingPolicy = true
			out.Constraints[tag[0]] = tag[1:]
			if !hasPrice {
				if cur := strings.ToUpper(strings.TrimSpace(typedPolicy.Currency)); cur != "" {
					out.BasePriceCurrency = cur
				}
			}
			policyDest = extractConduitPolicyDestinations(typedPolicy)
			for _, c := range policyDest.countries {
				addCountry(c)
			}
			for _, rg := range policyDest.regions {
				addRegion(rg)
			}
		case "weight-min", "weight-max", "dim-min", "dim-max", "price-weight", "price-volume", "price-distance":
			out.Constraints[tag[0]] = tag[1:]
		}
	}

	if strings.TrimSpace(out.DTag) == "" || out.Title == "" || (!hasPrice && !hasShippingPolicy) {
		return nil, fmt.Errorf("kind:30406 requires d, title, and price or conduit_shipping_policy tags")
	}

	// Project country prefixes from ISO-3166-2 regions (e.g. "US-TX" -> "US") so region-scoped
	// options remain discoverable under country-level eligibility checks.
	for _, rg := range out.Regions {
		if cc := CountryFromISORegion(rg); cc != "" {
			addCountry(cc)
		}
	}

	out.HasFlatPrice = hasPrice
	if hasShippingPolicy {
		if hasPrice {
			out.Constraints["pricing_mode"] = "flat"
		} else {
			out.Constraints["pricing_mode"] = "calculated"
		}
		if policyDest.originCountry != "" {
			out.Constraints["origin_country"] = policyDest.originCountry
		}
		originCovered := policyDest.originCoveredByRules

		switch {
		case tagWorldwide || policyDest.explicitWorldwide || (policyDest.intlWildcard && (policyDest.originCountry == "" || originCovered)):
			out.Constraints["destination_scope"] = "worldwide"
		case policyDest.intlWildcard && policyDest.originCountry != "" && !originCovered:
			out.Constraints["destination_scope"] = "international_only"
		case len(out.Countries) > 0:
			out.Constraints["destination_scope"] = "countries"
		default:
			out.Constraints["destination_scope"] = "unresolved"
		}
	} else if tagWorldwide {
		out.Constraints["destination_scope"] = "worldwide"
	}
	out.Coordinate = fmt.Sprintf("30406:%s:%s", pk, out.DTag)
	return out, nil
}

func ParseProductListing(ev nostr.Event) (*ParsedProductListing, error) {
	if ev.Kind != KindProductListing {
		return nil, fmt.Errorf("expected kind 30402, got %d", ev.Kind)
	}
	pk := ev.PubKey.Hex()
	out := &ParsedProductListing{
		EventID:          ev.ID.Hex(),
		Pubkey:           pk,
		Content:          ev.Content,
		ProductType:      "simple",
		ProductFormat:    "digital",
		Visibility:       "on-sale",
		Status:           "active",
		PriceCurrency:    "SAT",
		Specs:            map[string]string{},
		HasValidVariants: true,
		CreatedAt:        int64(ev.CreatedAt),
	}

	var hasPrice, sawD bool
	for idx, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "d":
			if !sawD {
				sawD = true
				out.DTag = tag[1]
			}
		case "title":
			out.Title = strings.TrimSpace(tag[1])
		case "summary":
			out.Summary = tag[1]
		case "price":
			amt, err := parseFiniteNonNegFloat(tag[1], maxNumeric18_8)
			if err != nil {
				return nil, fmt.Errorf("invalid product price amount")
			}
			hasPrice = true
			out.PriceAmount = amt
			if len(tag) >= 3 && strings.TrimSpace(tag[2]) != "" {
				out.PriceCurrency = strings.ToUpper(strings.TrimSpace(tag[2]))
			}
			if len(tag) >= 4 {
				out.PriceFrequency = tag[3]
			}
		case "type":
			t := strings.ToLower(strings.TrimSpace(tag[1]))
			if t == "simple" || t == "variable" || t == "variation" {
				out.ProductType = t
			}
			if len(tag) >= 3 {
				f := strings.ToLower(strings.TrimSpace(tag[2]))
				if f == "digital" || f == "physical" {
					out.ProductFormat = f
				}
			}
		case "visibility":
			v := strings.ToLower(strings.TrimSpace(tag[1]))
			if v == "hidden" || v == "on-sale" || v == "pre-order" {
				out.Visibility = v
			}
		case "status":
			s := strings.ToLower(strings.TrimSpace(tag[1]))
			if s == "active" || s == "sold" || s == "draft" || s == "hidden" {
				out.Status = s
			}
		case "stock", "quantity":
			if sq, err := strconv.Atoi(strings.TrimSpace(tag[1])); err == nil && sq >= 0 {
				out.Stock = &sq
			}
		case "image":
			img := ProductImage{URL: tag[1], Order: idx}
			if len(tag) >= 3 {
				img.Dimensions = tag[2]
			}
			if len(tag) >= 4 {
				if ord, err := strconv.Atoi(strings.TrimSpace(tag[3])); err == nil {
					img.Order = ord
				}
			}
			out.Images = append(out.Images, img)
		case "spec":
			if len(tag) >= 3 {
				out.Specs[tag[1]] = tag[2]
			}
		case "weight":
			if w, err := parseFiniteNonNegFloat(tag[1], maxNumeric12_4); err == nil {
				out.WeightValue = &w
				if len(tag) >= 3 {
					out.WeightUnit = tag[2]
				}
			}
		case "dim":
			out.Dimensions = strings.Join(tag[1:], " ")
		case "location":
			out.Location = tag[1]
		case "g":
			out.Geohash = tag[1]
		case "t":
			out.Categories = appendUniqueStr(out.Categories, strings.ToLower(strings.TrimSpace(tag[1])))
		case "shipping_option":
			ref := ShippingRef{Coordinate: tag[1]}
			if len(tag) >= 3 && strings.TrimSpace(tag[2]) != "" {
				ec, err := parseFiniteNonNegFloat(tag[2], maxNumeric18_8)
				if err != nil {
					return nil, fmt.Errorf("invalid shipping_option extra_cost")
				}
				ref.ExtraCost = ec
			}
			if strings.TrimSpace(ref.Coordinate) != "" {
				out.ShippingRefs = append(out.ShippingRefs, ref)
			}
		case "a":
			// Distinguish parent product (30402:), collection (30405:), vs legacy PR #15 offer rows
			if len(tag) >= 4 && tag[3] == "offer" {
				continue
			}
			if strings.HasPrefix(tag[1], "30402:") && out.ParentCoordinate == "" {
				out.ParentCoordinate = tag[1]
			} else if strings.HasPrefix(tag[1], "30405:") {
				out.CollectionCoordinates = appendUniqueStr(out.CollectionCoordinates, tag[1])
			}
		}
	}

	if out.Visibility == "hidden" {
		out.Status = "hidden"
	} else if out.Stock != nil && *out.Stock == 0 && out.Status == "active" {
		out.Status = "sold"
	}

	if strings.TrimSpace(out.DTag) == "" || out.Title == "" || !hasPrice {
		return nil, fmt.Errorf("kind:30402 requires d, title, and price tags")
	}

	sort.SliceStable(out.Images, func(i, j int) bool {
		return out.Images[i].Order < out.Images[j].Order
	})
	for _, img := range out.Images {
		out.ImageURLs = append(out.ImageURLs, img.URL)
	}

	out.Coordinate = fmt.Sprintf("30402:%s:%s", pk, out.DTag)
	out.HasImages = len(out.ImageURLs) > 0
	if out.ProductType == "variation" && out.ParentCoordinate == "" {
		out.HasValidVariants = false
	}

	// Shopping Readiness per Conduit Feeds V1 Scope:
	// Digital products require valid pricing + images + valid variants;
	// Physical products require images + valid variants + weight/dimensions + shipping/pickup policy.
	if out.ProductFormat == "digital" {
		out.HasValidFulfillment = true
	} else {
		hasSizeOrWeight := out.WeightValue != nil || out.Dimensions != ""
		hasShippingOrLocation := len(out.ShippingRefs) > 0 || out.Location != ""
		out.HasValidFulfillment = hasSizeOrWeight && hasShippingOrLocation
	}

	score := 0.25 // Valid required fields baseline
	if out.HasImages {
		score += 0.30
	}
	if out.HasValidVariants {
		score += 0.15
	}
	if out.HasValidFulfillment {
		score += 0.30
	}
	out.ReadinessScore = clamp01(score)
	return out, nil
}
