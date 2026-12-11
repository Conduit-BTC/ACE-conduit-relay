package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
)

const (
	maxNumeric18_8 = 9_999_999_999.0
	maxNumeric12_4 = 99_999_999.0
)

// ComputeEventTermsHash implements the PR #15 Redesign deterministic terms verification:
// lowercase hex SHA-256 of canonical JSON array [start, end, location, collection_mode, collection_policy, rate_bps].
func ComputeEventTermsHash(startTS, endTS int64, location, collectionMode, collectionPolicy string, rateBPS int) string {
	if collectionMode == "" {
		collectionMode = "direct"
	}
	if collectionPolicy == "" {
		collectionPolicy = "optional"
	}
	tuple := []any{startTS, endTS, location, collectionMode, collectionPolicy, rateBPS}
	raw, _ := json.Marshal(tuple)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ExtractIndexedTagValues builds 'key:value' tokens for single-letter indexable NIP-01 tags ('a', 'd', 'e', 'p', 't', 'g', 'k').
// Per NIP-01, the first `d` tag value is preserved verbatim as the addressable event's identifier.
func ExtractIndexedTagValues(tags nostr.Tags) (dTag string, indexed []string) {
	seen := make(map[string]struct{})
	var sawD bool
	for _, t := range tags {
		if len(t) < 2 {
			continue
		}
		if t[0] == "d" && !sawD {
			sawD = true
			dTag = t[1]
		}
		if len(t[0]) == 1 {
			tok := t[0] + ":" + t[1]
			if _, ok := seen[tok]; !ok {
				seen[tok] = struct{}{}
				indexed = append(indexed, tok)
			}
		}
	}
	return dTag, indexed
}

func ParseProfile(ev nostr.Event) (*ParsedProfile, error) {
	if ev.Kind != KindProfile {
		return nil, fmt.Errorf("expected kind 0, got %d", ev.Kind)
	}
	var raw map[string]any
	if strings.TrimSpace(ev.Content) != "" {
		if err := json.Unmarshal([]byte(ev.Content), &raw); err != nil {
			return nil, fmt.Errorf("invalid kind:0 json: %w", err)
		}
	}
	if raw == nil {
		raw = map[string]any{}
	}

	pkHex := ev.PubKey.Hex()
	p := &ParsedProfile{
		Pubkey:             pkHex,
		Npub:               nip19.EncodeNpub(ev.PubKey),
		Name:               strField(raw, "name"),
		DisplayName:        strField(raw, "display_name"),
		About:              strField(raw, "about"),
		Picture:            strField(raw, "picture"),
		Banner:             strField(raw, "banner"),
		Website:            strField(raw, "website"),
		NIP05:              strField(raw, "nip05"),
		LUD16:              strField(raw, "lud16"),
		PaymentPreference:  "manual",
		ReturnPolicy:       strField(raw, "return_policy"),
		CancellationPolicy: strField(raw, "cancellation_policy"),
		FulfillmentTerms:   strField(raw, "fulfillment_terms"),
		CreatedAt:          int64(ev.CreatedAt),
	}
	if hrs, ok := raw["opening_hours"].(map[string]any); ok {
		p.OpeningHours = hrs
	}

	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "payment_preference":
			if tag[1] == "manual" || tag[1] == "ecash" || tag[1] == "lud16" {
				p.PaymentPreference = tag[1]
			}
		case "social_pubkey", "linked_pubkey":
			if nostr.IsValid32ByteHex(tag[1]) {
				p.LinkedSocialPubkey = strings.ToLower(tag[1])
			}
		case "t":
			p.MerchantCategories = appendUniqueStr(p.MerchantCategories, strings.ToLower(strings.TrimSpace(tag[1])))
		case "service_area":
			for _, code := range tag[1:] {
				norm := strings.ToUpper(strings.TrimSpace(code))
				p.ServiceAreas = appendUniqueStr(p.ServiceAreas, norm)
				if prefix, _, hasSub := strings.Cut(norm, "-"); hasSub && len(prefix) == 2 {
					p.ServiceAreas = appendUniqueStr(p.ServiceAreas, prefix)
				}
			}
		case "fulfillment":
			for _, f := range tag[1:] {
				p.SupportedFulfillment = appendUniqueStr(p.SupportedFulfillment, strings.ToLower(strings.TrimSpace(f)))
			}
		case "return_policy":
			p.ReturnPolicy = tag[1]
		case "cancellation_policy":
			p.CancellationPolicy = tag[1]
		case "fulfillment_terms":
			p.FulfillmentTerms = tag[1]
		}
	}

	hasName := strings.TrimSpace(p.DisplayName) != "" || strings.TrimSpace(p.Name) != ""
	p.HasCompleteProfile = hasName && strings.TrimSpace(p.About) != "" && strings.TrimSpace(p.Picture) != ""
	p.HasValidLUD16 = strings.Contains(p.LUD16, "@") && len(p.LUD16) >= 5
	return p, nil
}

func ParseWoTAssertion(ev nostr.Event, defaultObserver string) (*ParsedWoTAssertion, error) {
	if ev.Kind != KindNIP85UserAssert {
		return nil, fmt.Errorf("expected kind 30382, got %d", ev.Kind)
	}
	out := &ParsedWoTAssertion{
		ObserverPubkey: strings.ToLower(defaultObserver),
		CreatedAt:      int64(ev.CreatedAt),
	}
	if out.ObserverPubkey == "" {
		out.ObserverPubkey = ev.PubKey.Hex()
	}

	var explicitScore, sawD bool
	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "d":
			if !sawD {
				sawD = true
				cand := strings.ToLower(tag[1])
				if nostr.IsValid32ByteHex(cand) {
					out.SubjectPubkey = cand
				}
			}
		case "observer", "P":
			cand := strings.ToLower(strings.TrimSpace(tag[1]))
			if nostr.IsValid32ByteHex(cand) {
				out.ObserverPubkey = cand
			}
		case "rank":
			if r, err := strconv.Atoi(strings.TrimSpace(tag[1])); err == nil {
				if r < 0 {
					r = 0
				}
				if r > 100 {
					r = 100
				}
				out.Rank = r
			}
		case "score":
			if s, err := strconv.ParseFloat(strings.TrimSpace(tag[1]), 64); err == nil && !math.IsNaN(s) && !math.IsInf(s, 0) {
				explicitScore = true
				out.Score = clamp01(s)
			}
		case "followers":
			if v, err := strconv.Atoi(strings.TrimSpace(tag[1])); err == nil && v >= 0 {
				out.Followers = v
			}
		case "muters", "muter_cnt":
			if v, err := strconv.Atoi(strings.TrimSpace(tag[1])); err == nil && v >= 0 {
				out.Muters = v
			}
		case "reports", "reports_cnt_recd":
			if v, err := strconv.Atoi(strings.TrimSpace(tag[1])); err == nil && v >= 0 {
				out.Reports = v
			}
		case "zap_amt_recd":
			if v, err := strconv.ParseInt(strings.TrimSpace(tag[1]), 10, 64); err == nil && v >= 0 {
				out.ZapSatsRecd = v
			}
		}
	}
	if out.SubjectPubkey == "" {
		return nil, fmt.Errorf("kind:30382 missing valid 64-hex d tag")
	}
	if !explicitScore {
		// NIP-85 rank is normalized 0..100
		out.Score = clamp01(float64(out.Rank) / 100.0)
	}
	return out, nil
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

	var hasPrice, sawD bool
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
					out.Countries = appendUniqueStr(out.Countries, cc)
				}
			}
		case "region":
			for _, r := range tag[1:] {
				if rc := strings.ToUpper(strings.TrimSpace(r)); rc != "" {
					out.Regions = appendUniqueStr(out.Regions, rc)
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
		case "weight-min", "weight-max", "dim-min", "dim-max", "price-weight", "price-volume", "price-distance":
			out.Constraints[tag[0]] = tag[1:]
		}
	}

	if strings.TrimSpace(out.DTag) == "" || out.Title == "" || !hasPrice {
		return nil, fmt.Errorf("kind:30406 requires d, title, and price tags")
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

func ParseCalendarOccurrence(ev nostr.Event) (*ParsedCalendarOccurrence, error) {
	if ev.Kind != KindCalendarDate && ev.Kind != KindCalendarTime && ev.Kind != KindCalendarSeries {
		return nil, fmt.Errorf("unsupported calendar kind %d", ev.Kind)
	}
	pk := ev.PubKey.Hex()
	out := &ParsedCalendarOccurrence{
		EventID:         ev.ID.Hex(),
		OrganizerPubkey: pk,
		Kind:            int(ev.Kind),
		Description:     ev.Content,
		Status:          "active",
		CreatedAt:       int64(ev.CreatedAt),
	}

	var sawD bool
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
		case "title", "name":
			if out.Title == "" {
				out.Title = strings.TrimSpace(tag[1])
			}
		case "summary":
			out.Summary = tag[1]
		case "start":
			if ts, err := strconv.ParseInt(tag[1], 10, 64); err == nil {
				out.StartTS = &ts
			}
		case "end":
			if ts, err := strconv.ParseInt(tag[1], 10, 64); err == nil {
				out.EndTS = &ts
			}
		case "start_tzid":
			out.Timezone = tag[1]
		case "location":
			out.Location = tag[1]
		case "g":
			out.Geohash = tag[1]
		case "status":
			if strings.EqualFold(tag[1], "cancelled") {
				out.Status = "cancelled"
			}
		case "a":
			if ev.Kind == KindCalendarSeries && (strings.HasPrefix(tag[1], "31922:") || strings.HasPrefix(tag[1], "31923:")) {
				out.MemberCoordinates = appendUniqueStr(out.MemberCoordinates, tag[1])
			}
		}
	}

	if strings.TrimSpace(out.DTag) == "" || out.Title == "" {
		return nil, fmt.Errorf("calendar event requires d and title/name")
	}
	if ev.Kind == KindCalendarTime && (out.StartTS == nil || out.EndTS == nil || *out.EndTS <= *out.StartTS) {
		return nil, fmt.Errorf("timed occurrence kind:31923 requires explicit start < end unix timestamps")
	}
	out.Coordinate = fmt.Sprintf("%d:%s:%s", ev.Kind, pk, out.DTag)
	return out, nil
}

// ParseEventMarket parses kind:30409 supporting BOTH the PR #15 Three-Layer Redesign
// (`status`, `schedule`, 5-elem `collection` with direct|split|custodial) AND legacy PR #15 (`event_market`, `a`).
func ParseEventMarket(ev nostr.Event) (*ParsedEventMarket, error) {
	if ev.Kind != KindEventMarket {
		return nil, fmt.Errorf("expected kind 30409, got %d", ev.Kind)
	}
	pk := ev.PubKey.Hex()
	out := &ParsedEventMarket{
		EventID:          ev.ID.Hex(),
		OrganizerPubkey:  pk,
		Description:      ev.Content,
		Status:           "open",
		CollectionMode:   "direct",
		CollectionPolicy: "optional",
		CreatedAt:        int64(ev.CreatedAt),
	}

	seenMerchants := make(map[string]struct{})
	var sawD bool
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
		case "status":
			if tag[1] == "open" || tag[1] == "closed" {
				out.Status = tag[1]
			}
		case "event_market":
			// Legacy PR #15 compatibility: ["event_market", "3", "<open|closed>"]
			if len(tag) >= 3 && (tag[2] == "open" || tag[2] == "closed") {
				out.Status = tag[2]
			}
		case "schedule", "a":
			if out.ScheduleCoordinate == "" && (strings.HasPrefix(tag[1], "31922:") || strings.HasPrefix(tag[1], "31923:") || strings.HasPrefix(tag[1], "31924:")) {
				out.ScheduleCoordinate = tag[1]
			}
		case "collection":
			// PR #15 Redesign: ["collection", "<direct|split|custodial>", "<optional|required>", "<rate_bps>", "<terms>"]
			// Legacy PR #15:   ["collection", "<optional|required>", "<rate_bps>", "<terms>"]
			if len(tag) >= 5 && (tag[1] == "direct" || tag[1] == "split" || tag[1] == "custodial") {
				if tag[2] != "optional" && tag[2] != "required" {
					return nil, fmt.Errorf("invalid collection policy %q", tag[2])
				}
				bps, err := strconv.Atoi(strings.TrimSpace(tag[3]))
				if err != nil || bps < 0 || bps > 10000 {
					return nil, fmt.Errorf("invalid collection rate_bps (must be 0..10000)")
				}
				out.CollectionMode = tag[1]
				out.CollectionPolicy = tag[2]
				out.CollectionRateBPS = bps
				out.CollectionTerms = tag[4]
			} else if len(tag) >= 4 && (tag[1] == "optional" || tag[1] == "required") {
				bps, err := strconv.Atoi(strings.TrimSpace(tag[2]))
				if err != nil || bps < 0 || bps > 10000 {
					return nil, fmt.Errorf("invalid collection rate_bps (must be 0..10000)")
				}
				out.CollectionMode = "custodial"
				out.CollectionPolicy = tag[1]
				out.CollectionRateBPS = bps
				out.CollectionTerms = tag[3]
			}
		case "merchant":
			mpk := strings.ToLower(strings.TrimSpace(tag[1]))
			if !nostr.IsValid32ByteHex(mpk) {
				continue
			}
			if _, exists := seenMerchants[mpk]; exists {
				continue
			}
			seenMerchants[mpk] = struct{}{}
			entry := AdmittedMerchant{Pubkey: mpk}
			if len(tag) >= 4 && (tag[2] == "merchant_present" || tag[2] == "organizer_handoff") {
				entry.Handoff = tag[2]
				entry.PickupLabel = tag[3]
			}
			out.AdmittedMerchants = append(out.AdmittedMerchants, entry)
			out.AdmittedPubkeys = append(out.AdmittedPubkeys, mpk)
		}
	}

	if strings.TrimSpace(out.DTag) == "" || out.Title == "" || out.ScheduleCoordinate == "" {
		return nil, fmt.Errorf("kind:30409 requires d, title, and schedule reference")
	}
	out.Coordinate = fmt.Sprintf("30409:%s:%s", pk, out.DTag)
	return out, nil
}

// ParseMerchantBooth parses PR #15 Redesign kind:30410 Merchant Booth & Offer events.
func ParseMerchantBooth(ev nostr.Event) (*ParsedMerchantBooth, error) {
	if ev.Kind != KindMerchantBooth {
		return nil, fmt.Errorf("expected kind 30410, got %d", ev.Kind)
	}
	pk := ev.PubKey.Hex()
	out := &ParsedMerchantBooth{
		EventID:        ev.ID.Hex(),
		MerchantPubkey: pk,
		Status:         "accepted",
		CreatedAt:      int64(ev.CreatedAt),
	}

	itemCounts := make(map[string]int)
	var candidateOffers []ParsedBoothOffer
	expectedPrefix := "30402:" + pk + ":"
	var sawD bool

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
		case "market":
			if strings.HasPrefix(tag[1], "30409:") {
				out.MarketCoordinate = tag[1]
			}
		case "occurrence":
			if strings.HasPrefix(tag[1], "31922:") || strings.HasPrefix(tag[1], "31923:") {
				out.OccurrenceCoordinate = tag[1]
				if len(tag) >= 3 && nostr.IsValid32ByteHex(tag[2]) {
					out.OccurrenceEventID = strings.ToLower(tag[2])
				}
			}
		case "terms_hash":
			if nostr.IsValid32ByteHex(tag[1]) {
				out.TermsHash = strings.ToLower(tag[1])
			}
		case "status":
			if tag[1] == "accepted" || tag[1] == "declined" {
				out.Status = tag[1]
			}
		case "handoff":
			if len(tag) >= 3 && (tag[1] == "merchant_present" || tag[1] == "organizer_handoff") {
				out.HandoffMode = tag[1]
				out.PickupLabel = tag[2]
			}
		case "collection":
			if len(tag) >= 5 && (tag[1] == "direct" || tag[1] == "split" || tag[1] == "custodial") {
				if tag[2] != "optional" && tag[2] != "required" {
					return nil, fmt.Errorf("invalid booth collection policy %q", tag[2])
				}
				bps, err := strconv.Atoi(strings.TrimSpace(tag[3]))
				if err != nil || bps < 0 || bps > 10000 {
					return nil, fmt.Errorf("invalid booth collection rate_bps (must be 0..10000)")
				}
				out.CollectionMode = tag[1]
				out.CollectionPolicy = tag[2]
				out.CollectionRateBPS = &bps
				out.CollectionTerms = tag[4]
			}
		case "item":
			// ["item", "30402:<merchant_pubkey>:<product_d>", "<quantity>", "<optional_amount>", "<optional_currency>", "<optional_freq>"]
			if len(tag) < 3 || !strings.HasPrefix(tag[1], expectedPrefix) {
				continue
			}
			prodCoord := tag[1]
			itemCounts[prodCoord]++
			if itemCounts[prodCoord] > 1 {
				// Duplicate SKU rows make the affected offer unusable per spec
				continue
			}

			offer := ParsedBoothOffer{ProductCoordinate: prodCoord}
			if tag[2] != "" {
				q, err := strconv.Atoi(strings.TrimSpace(tag[2]))
				if err != nil || q < 0 {
					continue
				}
				offer.Quantity = &q
			}

			// Optional price override requires BOTH amount and ISO currency
			if len(tag) >= 4 && tag[3] != "" {
				if len(tag) < 5 || strings.TrimSpace(tag[4]) == "" {
					continue
				}
				amt, err := parseFiniteNonNegFloat(tag[3], maxNumeric18_8)
				if err != nil {
					continue
				}
				offer.OverridePriceAmount = &amt
				offer.OverridePriceCurrency = strings.ToUpper(strings.TrimSpace(tag[4]))
				if len(tag) >= 6 {
					offer.OverridePriceFrequency = tag[5]
				}
			}
			candidateOffers = append(candidateOffers, offer)
		}
	}

	for _, off := range candidateOffers {
		if itemCounts[off.ProductCoordinate] == 1 {
			out.Offers = append(out.Offers, off)
		}
	}

	if strings.TrimSpace(out.DTag) == "" || out.MarketCoordinate == "" || out.OccurrenceCoordinate == "" || out.TermsHash == "" {
		return nil, fmt.Errorf("kind:30410 requires d, market, occurrence, and 64-hex terms_hash")
	}
	out.Coordinate = fmt.Sprintf("30410:%s:%s", pk, out.DTag)
	return out, nil
}

func strField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func appendUniqueStr(slice []string, val string) []string {
	if val == "" {
		return slice
	}
	for _, s := range slice {
		if s == val {
			return slice
		}
	}
	return append(slice, val)
}

func parseFiniteNonNegFloat(raw string, maxVal float64) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || (maxVal > 0 && v > maxVal) {
		return 0, fmt.Errorf("invalid numeric value %q", raw)
	}
	return v, nil
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
