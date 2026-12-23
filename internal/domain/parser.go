package domain

import (
	"crypto/sha256"
	"encoding/hex"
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

// ComputeEventTermsHash returns the Open Markets event terms hash for a timed (kind:31923) occurrence:
// SHA-256 of the canonical JSON array [start, end, location, collection_mode, collection_policy, rate_bps].
func ComputeEventTermsHash(startTS, endTS int64, location, collectionMode, collectionPolicy string, rateBPS int) string {
	return eventTermsHash(startTS, endTS, location, collectionMode, collectionPolicy, rateBPS)
}

// ComputeAllDayEventTermsHash is ComputeEventTermsHash for an all-day (kind:31922) occurrence, whose
// start and end are the published YYYY-MM-DD strings. A missing end is "".
func ComputeAllDayEventTermsHash(startDate, endDate, location, collectionMode, collectionPolicy string, rateBPS int) string {
	return eventTermsHash(startDate, endDate, location, collectionMode, collectionPolicy, rateBPS)
}

func eventTermsHash(start, end any, location, collectionMode, collectionPolicy string, rateBPS int) string {
	if collectionMode == "" {
		collectionMode = "direct"
	}
	if collectionPolicy == "" {
		collectionPolicy = "optional"
	}
	return canonicalJSONHash(start, end, location, collectionMode, collectionPolicy, rateBPS)
}

// MerchantBoothDTag returns the required kind:30410 `d` for one market and occurrence pair.
func MerchantBoothDTag(marketCoordinate, occurrenceCoordinate string) string {
	return canonicalJSONHash(marketCoordinate, occurrenceCoordinate)
}

// encoding/json escapes &, <, >, U+2028 and U+2029, which NIP-01 serialization keeps verbatim.
var nip01Escaper = strings.NewReplacer(
	"\\", `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\b", `\b`, "\f", `\f`,
)

// canonicalJSONHash hashes a JSON array of strings and integers using NIP-01 escaping and no whitespace.
func canonicalJSONHash(values ...any) string {
	parts := make([]string, len(values))
	for i, v := range values {
		if s, ok := v.(string); ok {
			parts[i] = `"` + nip01Escaper.Replace(s) + `"`
		} else {
			parts[i] = fmt.Sprint(v)
		}
	}
	sum := sha256.Sum256([]byte("[" + strings.Join(parts, ",") + "]"))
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
