package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"github.com/conduit-market/newrelay/internal/config"
	"github.com/conduit-market/newrelay/internal/domain"
)

type ctxKey string

const authedPubkeyKey ctxKey = "nip98_pubkey"

func GetNIP98Pubkey(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(authedPubkeyKey).(string)
	return v, ok && v != ""
}

// RequireNIP98 verifies a signed Nostr kind:27235 HTTP Auth event (NIP-98) in Authorization: Nostr <base64>.
func RequireNIP98(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pk, err := VerifyNIP98Request(r, 60*time.Second)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		ctx := context.WithValue(r.Context(), authedPubkeyKey, pk)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func VerifyNIP98Request(r *http.Request, maxSkew time.Duration) (string, error) {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(hdr, "Nostr ") {
		return "", fmt.Errorf("missing Authorization: Nostr <base64_kind_27235> header")
	}
	rawJSON, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(hdr, "Nostr ")))
	if err != nil {
		return "", fmt.Errorf("invalid base64 NIP-98 token")
	}

	var ev nostr.Event
	if err := json.Unmarshal(rawJSON, &ev); err != nil {
		return "", fmt.Errorf("invalid NIP-98 event json")
	}
	if ev.Kind != domain.KindNIP98HTTPAuth {
		return "", fmt.Errorf("expected NIP-98 kind 27235, got %d", ev.Kind)
	}
	if !ev.CheckID() || !ev.VerifySignature() {
		return "", fmt.Errorf("invalid NIP-98 schnorr signature")
	}

	diff := math.Abs(float64(time.Now().Unix() - int64(ev.CreatedAt)))
	if diff > maxSkew.Seconds() {
		return "", fmt.Errorf("NIP-98 token timestamp outside ±%ds window", int(maxSkew.Seconds()))
	}

	methodTag := ev.Tags.Find("method")
	if len(methodTag) < 2 || !strings.EqualFold(methodTag[1], r.Method) {
		return "", fmt.Errorf("NIP-98 method mismatch")
	}

	uTag := ev.Tags.Find("u")
	if len(uTag) < 2 {
		return "", fmt.Errorf("NIP-98 URL mismatch")
	}
	parsedU, err := url.Parse(uTag[1])
	if err != nil || parsedU.RequestURI() != r.URL.RequestURI() || (r.Host != "" && !strings.EqualFold(parsedU.Host, r.Host)) {
		return "", fmt.Errorf("NIP-98 URL mismatch")
	}

	return ev.PubKey.Hex(), nil
}

// AppGateMiddleware enforces CORS for Conduit's buyer/merchant apps and optional X-Conduit-App-Key gating.
// Requests carrying an L402 Authorization token bypass app-key gating so external paid agents can access L402 endpoints.
func AppGateMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	allowAll := len(cfg.AllowedAppOrigins) == 1 && cfg.AllowedAppOrigins[0] == "*"
	originMap := make(map[string]struct{}, len(cfg.AllowedAppOrigins))
	for _, o := range cfg.AllowedAppOrigins {
		originMap[strings.ToLower(o)] = struct{}{}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if allowAll {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else if origin != "" {
				if _, ok := originMap[strings.ToLower(origin)]; ok {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Vary", "Origin")
				}
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, X-Conduit-App-Key, X-Shopper-Country, X-Shopper-Region")
			w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate")

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			if len(cfg.ConduitAppAPIKeys) > 0 && !strings.HasPrefix(r.Header.Get("Authorization"), "L402 ") {
				appKey := strings.TrimSpace(r.Header.Get("X-Conduit-App-Key"))
				if _, valid := cfg.ConduitAppAPIKeys[appKey]; !valid {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_ = json.NewEncoder(w).Encode(map[string]string{
						"error": "endpoint gated to Conduit applications or L402 Lightning callers",
					})
					return
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}
