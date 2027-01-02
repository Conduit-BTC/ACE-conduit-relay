package rules

import (
	"strings"
)

// User grants never authorize API delivery, even for the same public key.
func IsApplicationCapability(key string) bool {
	return strings.HasPrefix(key, "feed:") ||
		strings.HasPrefix(key, "lookup:") ||
		key == "wot:export" ||
		key == "merchant:profile" ||
		key == "merchant:profile_enriched"
}

const (
	AccessAppOrL402 AccessMode = "app_or_l402"
	AccessAppOnly   AccessMode = "app_only"
)

// ApplicationPolicy returns the same decision inputs for HTTP and ContextVM.
// Only existing zero-price routes default to public. Paid routes fail closed
// if both their ruleset and their configured fallback lack a price.
func (e *Engine) ApplicationPolicy(key string, fallback int64) CapabilityPolicy {
	if !IsApplicationCapability(key) {
		return CapabilityPolicy{}
	}
	pol, ok := e.Capability(key)
	if !ok {
		pol = CapabilityPolicy{Enabled: true, AccessMode: AccessPublic}
		if fallback > 0 || key == "wot:export" || key == "feed:firehose" || key == "merchant:profile_enriched" {
			pol.AccessMode = AccessAppOrL402
		}
		if strings.HasPrefix(key, "feed:custom:") {
			return CapabilityPolicy{}
		}
	}
	switch pol.AccessMode {
	case AccessMode("subscriber_or_l402"):
		pol.AccessMode = AccessAppOrL402
		if pol.PriceSats <= 0 {
			pol.PriceSats = fallback
		}
		if pol.PriceSats <= 0 {
			pol.Enabled = false
		}
	case AccessAppOrL402, AccessL402PerCall:
		if pol.PriceSats <= 0 {
			pol.PriceSats = fallback
		}
		if pol.PriceSats <= 0 {
			pol.Enabled = false
		}
	case AccessAppOnly, AccessPublic, AccessNIP98Free:
		pol.PriceSats = 0
	default:
		pol.Enabled = false
	}
	return pol
}
