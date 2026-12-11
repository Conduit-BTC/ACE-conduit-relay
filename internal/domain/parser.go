package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"fiatjaf.com/nostr"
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
