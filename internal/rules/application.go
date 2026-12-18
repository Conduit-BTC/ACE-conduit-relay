package rules

import (
	"slices"
	"strings"
)

// These capabilities belong to API callers. User subscriptions (including old
// wildcard grants) never pay for them, even when both use the same public key.
func IsApplicationCapability(key string) bool {
	return strings.HasPrefix(key, "feed:") || key == "wot:export" || key == "merchant:profile"
}

const (
	AccessAppOrL402 AccessMode = "app_or_l402"
	AccessAppOnly   AccessMode = "app_only"
)

// Normalize active Supabase overrides as well as files. Do not rewrite issued
// grants or turn an old subscriber-only route into a public endpoint.
func separateApplicationAccess(rs *MonetizationRuleset) {
	for name, tier := range rs.Tiers {
		tier.EntitledCapabilities = slices.DeleteFunc(tier.EntitledCapabilities, IsApplicationCapability)
		rs.Tiers[name] = tier
	}
	for key, pol := range rs.Capabilities {
		if !IsApplicationCapability(key) {
			continue
		}
		pol.AllowedTiers = nil
		switch pol.AccessMode {
		case AccessSubscriberOrL402:
			pol.AccessMode = AccessAppOrL402
		case AccessSubscriberOnly:
			pol.AccessMode = AccessAppOnly
		}
		rs.Capabilities[key] = pol
	}
}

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
		if fallback > 0 || key == "wot:export" || key == "feed:firehose" {
			pol.AccessMode = AccessAppOrL402
		}
		if strings.HasPrefix(key, "feed:custom:") {
			return CapabilityPolicy{}
		}
	}
	switch pol.AccessMode {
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
