package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/auth"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

// gateCapability enforces the JSON-configured `access_mode` (`public`, `nip98_free`,
// `subscriber_only`, `subscriber_or_l402`, `l402_per_call`) and sets entitlement context.
func (d *Dependencies) gateCapability(capKey string, l402CapName string, fallbackPrice int64) func(http.Handler) http.Handler {
	return d.gateCapabilityForActor(capKey, l402CapName, fallbackPrice, "")
}

func (d *Dependencies) gateCapabilityForActor(capKey string, l402CapName string, fallbackPrice int64, requiredPubkey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pol, hasPol := d.Rules.Capability(capKey)
			if !hasPol {
				mode := rules.AccessPublic
				if fallbackPrice > 0 {
					mode = rules.AccessL402PerCall
				}
				pol = rules.CapabilityPolicy{Enabled: true, AccessMode: mode, PriceSats: fallbackPrice}
			}
			if !pol.Enabled {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "capability '" + capKey + "' is currently disabled in the active monetization ruleset",
				})
				return
			}

			priceSats := pol.PriceSats
			if priceSats <= 0 {
				priceSats = fallbackPrice
			}
			nip98PK, hasNIP98 := auth.GetNIP98Pubkey(r.Context())

			switch pol.AccessMode {
			case rules.AccessPublic:
				entitled := false
				grant := "public"
				if hasNIP98 {
					if ok, tier := d.Rules.IsSubscriberEntitled(r.Context(), d.DB, nip98PK, capKey); ok {
						entitled = true
						grant = "subscriber_entitlement:" + tier
					}
				}
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, entitled)
				ctx = context.WithValue(ctx, accessGrantCtxKey, grant)
				next.ServeHTTP(w, r.WithContext(ctx))

			case rules.AccessNIP98Free:
				if !hasNIP98 {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "NIP-98 authentication required for " + capKey})
					return
				}
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, true)
				ctx = context.WithValue(ctx, accessGrantCtxKey, "nip98_authenticated")
				next.ServeHTTP(w, r.WithContext(ctx))

			case rules.AccessSubscriberOnly:
				if !hasNIP98 {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "NIP-98 subscriber authentication required for " + capKey})
					return
				}
				ok, tier := d.Rules.IsSubscriberEntitled(r.Context(), d.DB, nip98PK, capKey)
				if !ok {
					writeJSON(w, http.StatusForbidden, map[string]string{"error": "active paid subscription required for " + capKey})
					return
				}
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, true)
				ctx = context.WithValue(ctx, accessGrantCtxKey, "subscriber_entitlement:"+tier)
				next.ServeHTTP(w, r.WithContext(ctx))

			case rules.AccessSubscriberOrL402:
				// 1. Active paid subscribers bypass per-call L402 invoices automatically
				if hasNIP98 {
					if ok, tier := d.Rules.IsSubscriberEntitled(r.Context(), d.DB, nip98PK, capKey); ok {
						ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, true)
						ctx = context.WithValue(ctx, accessGrantCtxKey, "subscriber_entitlement:"+tier)
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
				}
				// 2. Freemium preview mode when `free_max_limit > 0` and caller did not attach an L402 header
				authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
				hasL402Hdr := strings.HasPrefix(authHdr, "L402 ") || strings.HasPrefix(authHdr, "LSAT ")
				if !hasL402Hdr && pol.Delivery.FreeMaxLimit > 0 {
					ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, false)
					ctx = context.WithValue(ctx, accessGrantCtxKey, "freemium_preview")
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				// 3. Otherwise challenge/consume L402 Lightning payment
				if d.L402 == nil {
					writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Lightning L402 payment rail disabled"})
					return
				}
				d.L402.RequirePaymentForActor(priceSats, l402CapName, requiredPubkey)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
					ctx := context.WithValue(r2.Context(), paidOrEntitledCtxKey, true)
					ctx = context.WithValue(ctx, accessGrantCtxKey, "l402_paid")
					next.ServeHTTP(w2, r2.WithContext(ctx))
				})).ServeHTTP(w, r)

			case rules.AccessL402PerCall:
				if d.L402 == nil {
					writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Lightning L402 payment rail disabled"})
					return
				}
				d.L402.RequirePaymentForActor(priceSats, l402CapName, requiredPubkey)(http.HandlerFunc(func(w2 http.ResponseWriter, r2 *http.Request) {
					ctx := context.WithValue(r2.Context(), paidOrEntitledCtxKey, true)
					ctx = context.WithValue(ctx, accessGrantCtxKey, "l402_paid")
					next.ServeHTTP(w2, r2.WithContext(ctx))
				})).ServeHTTP(w, r)

			default:
				next.ServeHTTP(w, r)
			}
		})
	}
}
