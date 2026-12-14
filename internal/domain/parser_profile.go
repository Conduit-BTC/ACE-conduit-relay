package domain

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
)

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
		case "reports", "reporters", "reports_cnt_recd":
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
