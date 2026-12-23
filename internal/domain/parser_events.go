package domain

import (
	"fmt"
	"strconv"
	"strings"
	"time"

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
			if ev.Kind == KindCalendarDate {
				out.StartDate = tag[1]
			} else if ts, err := strconv.ParseInt(tag[1], 10, 64); err == nil {
				out.StartTS = &ts
			}
		case "end":
			if ev.Kind == KindCalendarDate {
				out.EndDate = tag[1]
			} else if ts, err := strconv.ParseInt(tag[1], 10, 64); err == nil {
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
	if ev.Kind == KindCalendarDate {
		startTS, endTS, err := allDayWindow(out.StartDate, out.EndDate)
		if err != nil {
			return nil, err
		}
		out.StartTS, out.EndTS = &startTS, &endTS
	}
	out.Coordinate = fmt.Sprintf("%d:%s:%s", ev.Kind, pk, out.DTag)
	return out, nil
}

// allDayWindow returns when an all-day occurrence is under way anywhere: from its first date starting at
// UTC+14 until its last date ending at UTC-12. The NIP-52 end date is exclusive.
func allDayWindow(startDate, endDate string) (startTS, endTS int64, err error) {
	start, err := time.Parse(time.DateOnly, startDate)
	if err != nil {
		return 0, 0, fmt.Errorf("all-day occurrence kind:31922 requires a YYYY-MM-DD start")
	}
	end := start.AddDate(0, 0, 1)
	if endDate != "" {
		if end, err = time.Parse(time.DateOnly, endDate); err != nil || !end.After(start) {
			return 0, 0, fmt.Errorf("all-day occurrence kind:31922 end must be a YYYY-MM-DD date after start")
		}
	}
	return start.Add(-14 * time.Hour).Unix(), end.Add(12 * time.Hour).Unix(), nil
}

// rejectRepeatedTags enforces the tags that a market or booth may carry at most once.
func rejectRepeatedTags(tags nostr.Tags, names ...string) error {
	for _, name := range names {
		count := 0
		for _, tag := range tags {
			if len(tag) > 0 && tag[0] == name {
				count++
			}
		}
		if count > 1 {
			return fmt.Errorf("tag %q must appear at most once", name)
		}
	}
	return nil
}

func hasTagValue(tags nostr.Tags, name, value string) bool {
	for _, tag := range tags {
		if len(tag) >= 2 && tag[0] == name && tag[1] == value {
			return true
		}
	}
	return false
}

// coordinatePubkey returns the author of a `kind:pubkey:d` address, or "" when it is malformed.
func coordinatePubkey(coordinate string) string {
	parts := strings.SplitN(coordinate, ":", 3)
	if len(parts) != 3 || !nostr.IsValid32ByteHex(parts[1]) {
		return ""
	}
	return parts[1]
}

// ParseEventMarket parses a kind:30409 Open Markets event market. It also accepts `split` collection, an ACE
// extension, and the earlier `event_market` + `a` form.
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

	if err := rejectRepeatedTags(ev.Tags, "title", "status", "schedule", "collection"); err != nil {
		return nil, err
	}

	seenMerchants := make(map[string]struct{})
	var sawStatus, sawSchedule bool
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
			if tag[1] != "open" && tag[1] != "closed" {
				return nil, fmt.Errorf("invalid market status %q", tag[1])
			}
			sawStatus = true
			out.Status = tag[1]
		case "event_market":
			// Legacy PR #15 compatibility: ["event_market", "3", "<open|closed>"]
			if len(tag) >= 3 && (tag[2] == "open" || tag[2] == "closed") {
				out.Status = tag[2]
			}
		case "schedule", "a":
			isSchedule := tag[0] == "schedule"
			sawSchedule = sawSchedule || isSchedule
			if (isSchedule || out.ScheduleCoordinate == "") && (strings.HasPrefix(tag[1], "31922:") || strings.HasPrefix(tag[1], "31923:") || strings.HasPrefix(tag[1], "31924:")) {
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
				if tag[1] == "direct" && (tag[2] != "optional" || bps != 0) {
					return nil, fmt.Errorf("direct collection must be optional with rate_bps 0")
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
	if sawSchedule && (!sawStatus || !hasTagValue(ev.Tags, "schedule", out.ScheduleCoordinate) || !hasTagValue(ev.Tags, "a", out.ScheduleCoordinate)) {
		return nil, fmt.Errorf("kind:30409 requires status and a schedule repeated as an a tag")
	}
	if coordinatePubkey(out.ScheduleCoordinate) != pk {
		return nil, fmt.Errorf("market schedule must be authored by the organizer")
	}
	out.Coordinate = fmt.Sprintf("30409:%s:%s", pk, out.DTag)
	return out, nil
}

// ParseMerchantBooth parses a kind:30410 Open Markets merchant booth.
func ParseMerchantBooth(ev nostr.Event) (*ParsedMerchantBooth, error) {
	if ev.Kind != KindMerchantBooth {
		return nil, fmt.Errorf("expected kind 30410, got %d", ev.Kind)
	}
	pk := ev.PubKey.Hex()
	out := &ParsedMerchantBooth{
		EventID:        ev.ID.Hex(),
		MerchantPubkey: pk,
		CreatedAt:      int64(ev.CreatedAt),
	}
	if err := rejectRepeatedTags(ev.Tags, "market", "occurrence", "terms_hash", "status", "handoff", "collection"); err != nil {
		return nil, err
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
			if tag[1] != "accepted" && tag[1] != "declined" {
				return nil, fmt.Errorf("invalid booth status %q", tag[1])
			}
			out.Status = tag[1]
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
			} else {
				return nil, fmt.Errorf("invalid booth collection terms")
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

			// An incomplete override makes the offer unusable; it never falls back to the listing price.
			if len(tag) >= 4 {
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
	if out.Status == "" {
		return nil, fmt.Errorf("kind:30410 requires status")
	}
	if !hasTagValue(ev.Tags, "a", out.MarketCoordinate) || !hasTagValue(ev.Tags, "a", out.OccurrenceCoordinate) {
		return nil, fmt.Errorf("kind:30410 requires market and occurrence repeated as a tags")
	}
	if organizer := coordinatePubkey(out.MarketCoordinate); organizer == "" || coordinatePubkey(out.OccurrenceCoordinate) != organizer {
		return nil, fmt.Errorf("booth market and occurrence must have the same organizer")
	}
	if out.DTag != MerchantBoothDTag(out.MarketCoordinate, out.OccurrenceCoordinate) {
		return nil, fmt.Errorf("kind:30410 d must be the SHA-256 of its market and occurrence addresses")
	}
	out.Coordinate = fmt.Sprintf("30410:%s:%s", pk, out.DTag)
	return out, nil
}
