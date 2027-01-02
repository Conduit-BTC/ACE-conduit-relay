package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/auth"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

// gateCapability enforces the configured user or application access policy.
func (d *Dependencies) gateCapability(capKey string, l402CapName string, fallbackPrice int64) func(http.Handler) http.Handler {
	return d.gateCapabilityForActor(capKey, l402CapName, fallbackPrice, "")
}

// isEnrichedMerchantProfileRequest reports whether the request asks for enriched
// merchant data (§4.3: WoT, Brainstorm tags, readiness, engagement, or event participation).
func isEnrichedMerchantProfileRequest(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("view")), "enriched") {
		return true
	}
	fieldSet := parseFieldSet(r.URL.Query().Get("fields"))
	for _, f := range []string{"wot", "tags", "events", "social", "readiness"} {
		if fieldSet[f] {
			return true
		}
	}
	return false
}

// gateMerchantProfile charges 0 sats for basic profiles and 5 sats (or app waiver)
// for enriched profiles (§4.1–4.3).
func (d *Dependencies) gateMerchantProfile(next http.Handler) http.Handler {
	basicGate := d.gateCapability("merchant:profile", "merchant_profile", 0)
	enrichedGate := d.gateCapability("merchant:profile_enriched", "merchant_profile_enriched", 5)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isEnrichedMerchantProfileRequest(r) {
			enrichedGate(next).ServeHTTP(w, r)
			return
		}
		basicGate(next).ServeHTTP(w, r)
	})
}

// gateSearchFeed enforces 5 sats when searching within a verified event market catalog
// (`scope=event_catalog&market=...`) and 2 sats for standard search (§4.1, §4.3).
// Personal search observer permissions are checked before accepting L402 payment so
// unentitled shoppers are never charged for a denied personal search.
func (d *Dependencies) gateSearchFeed(next http.Handler) http.Handler {
	searchGate := d.gateCapability("feed:search", "feed_search", 2)
	catalogGate := d.gateCapability("feed:event_catalog", "feed_event_catalog", 5)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
		usesObserver := scope != "events" && scope != "event_catalog"
		observer := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("observer")))
		if usesObserver && observer != "" && observer != d.Cfg.ConduitRootObserverPubkey {
			var caller string
			if d.Cfg.NIP98AuthEnabled {
				caller, _ = auth.GetNIP98Pubkey(r.Context())
			}
			if observer == "me" {
				if caller == "" {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "observer=me requires NIP-98 authentication"})
					return
				}
				observer = caller
			} else if !nostr.IsValid32ByteHex(observer) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 64-hex observer pubkey"})
				return
			}
			if d.BS != nil {
				if err := d.BS.AuthorizeObserver(r.Context(), caller, observer); err != nil {
					switch {
					case errors.Is(err, brainstorm.ErrObserverAuth):
						writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
					case errors.Is(err, brainstorm.ErrObserverDenied):
						writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
					default:
						writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
					}
					return
				}
			}
		}
		if scope == "event_catalog" && strings.TrimSpace(r.URL.Query().Get("market")) != "" {
			catalogGate(next).ServeHTTP(w, r)
			return
		}
		searchGate(next).ServeHTTP(w, r)
	})
}

func (d *Dependencies) gateCapabilityForActor(capKey string, l402CapName string, fallbackPrice int64, requiredPubkey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			application := rules.IsApplicationCapability(capKey)
			var pol rules.CapabilityPolicy
			if application {
				pol = d.Rules.ApplicationPolicy(capKey, fallbackPrice)
			} else {
				var ok bool
				pol, ok = d.Rules.Capability(capKey)
				if !ok {
					mode := rules.AccessPublic
					if fallbackPrice > 0 {
						mode = rules.AccessL402PerCall
					}
					pol = rules.CapabilityPolicy{Enabled: true, AccessMode: mode, PriceSats: fallbackPrice}
				}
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
			_, hasNIP98 := auth.GetNIP98Pubkey(r.Context())

			// The application waiver covers read-only API delivery only. The handler
			// still verifies any user-specific operation, including personal search.
			if application && auth.IsFeedApp(r.Context()) && pol.AccessMode != rules.AccessNIP98Free {
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, true)
				next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, accessGrantCtxKey, "allowlisted_app")))
				return
			}
			switch pol.AccessMode {
			case rules.AccessAppOnly:
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "verified application required"})
				return
			case rules.AccessPublic:
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, false)
				next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, accessGrantCtxKey, "public")))

			case rules.AccessNIP98Free:
				if !hasNIP98 {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "NIP-98 authentication required for " + capKey})
					return
				}
				ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, true)
				ctx = context.WithValue(ctx, accessGrantCtxKey, "nip98_authenticated")
				next.ServeHTTP(w, r.WithContext(ctx))

			case rules.AccessAppOrL402:
				// 2. Freemium preview mode when `free_max_limit > 0` and caller did not attach an L402 header
				authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
				hasL402Hdr := strings.HasPrefix(authHdr, "L402 ") || strings.HasPrefix(authHdr, "LSAT ")
				// Only custom feeds enforce preview limits and field redaction.
				preview := strings.HasPrefix(capKey, "feed:custom:") && r.URL.Query().Get("full") != "true"
				if preview && !hasL402Hdr && pol.Delivery.FreeMaxLimit > 0 {
					ctx := context.WithValue(r.Context(), paidOrEntitledCtxKey, false)
					ctx = context.WithValue(ctx, accessGrantCtxKey, "freemium_preview")
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				fallthrough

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
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "unsupported capability access mode"})
			}
		})
	}
}
