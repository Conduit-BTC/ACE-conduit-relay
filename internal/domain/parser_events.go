package domain

import (
	"fmt"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
)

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
	var sawD, sawCollection bool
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
			if sawCollection {
				return nil, fmt.Errorf("duplicate market collection terms")
			}
			sawCollection = true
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
			} else {
				return nil, fmt.Errorf("invalid market collection terms")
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
