package rules

import (
	"strings"
	"time"
)

// EffectiveMerchantQuota resolves the same tier and limit for ingestion and merchant telemetry.
// An issued paid grant can intentionally have a smaller cap than the free tier.
func EffectiveMerchantQuota(tier string, storedCap int, subExp *time.Time, freeCap int, now time.Time) (string, int) {
	t := strings.ToLower(strings.TrimSpace(tier))
	if t == "" || t == "journeyman" || (subExp != nil && !now.Before(*subExp)) {
		return "journeyman", freeCap
	}
	if storedCap < 0 {
		return t, 0
	}
	return t, storedCap
}
