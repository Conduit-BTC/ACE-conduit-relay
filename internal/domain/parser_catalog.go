package domain

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
)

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

	var hasPrice, hasShippingPolicy, sawD bool
	seenCountries := make(map[string]struct{})
	seenRegions := make(map[string]struct{})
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
				if cc := strings.ToUpper(strings.TrimSpace(c)); cc != "" {
					if _, dup := seenCountries[cc]; !dup {
						seenCountries[cc] = struct{}{}
						out.Countries = append(out.Countries, cc)
					}
				}
			}
		case "region":
			for _, r := range tag[1:] {
				if rc := strings.ToUpper(strings.TrimSpace(r)); rc != "" {
					if _, dup := seenRegions[rc]; !dup {
						seenRegions[rc] = struct{}{}
						out.Regions = append(out.Regions, rc)
					}
				}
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
			hasShippingPolicy = true
			out.Constraints[tag[0]] = tag[1:]
			if !hasPrice {
				if cur := strings.ToUpper(strField(policyObj, "currency")); cur != "" {
					out.BasePriceCurrency = cur
				}
			}
		case "weight-min", "weight-max", "dim-min", "dim-max", "price-weight", "price-volume", "price-distance":
			out.Constraints[tag[0]] = tag[1:]
		}
	}

	if strings.TrimSpace(out.DTag) == "" || out.Title == "" || (!hasPrice && !hasShippingPolicy) {
		return nil, fmt.Errorf("kind:30406 requires d, title, and price or conduit_shipping_policy tags")
	}
	out.HasFlatPrice = hasPrice
	if hasShippingPolicy {
		if hasPrice {
			out.Constraints["pricing_mode"] = "flat"
		} else {
			out.Constraints["pricing_mode"] = "calculated"
		}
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
