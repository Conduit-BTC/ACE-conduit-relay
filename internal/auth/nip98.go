package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
)

type ctxKey string

const authedPubkeyKey ctxKey = "nip98_pubkey"

const maxNIP98TokenB64Len = 16 * 1024
const maxNIP98InspectBodyBytes = 128 * 1024

func GetNIP98Pubkey(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(authedPubkeyKey).(string)
	return v, ok && v != ""
}

// NIP98Verifier enforces NIP-98 HTTP Authentication (`kind: 27235`) with configurable `.env`
// enable/disable switches, single-use event ID anti-replay, SHA-256 `payload` body integrity,
// and `X-Nostr-Auth` co-existence alongside `Authorization: L402 ...`.
type NIP98Verifier struct {
	cfg    *config.Config
	replay *security.ReplayGuard
}

func NewNIP98Verifier(cfg *config.Config) *NIP98Verifier {
	return &NIP98Verifier{
		cfg:    cfg,
		replay: security.NewReplayGuard(32768),
	}
}

func ExtractNIP98Header(r *http.Request) string {
	if hdr := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(hdr, "Nostr ") {
		return hdr
	}
	if xHdr := strings.TrimSpace(r.Header.Get("X-Nostr-Auth")); strings.HasPrefix(xHdr, "Nostr ") {
		return xHdr
	}
	return ""
}

// OptionalMiddleware parses and strictly verifies NIP-98 credentials whenever provided on REST requests,
// and enforces NIP-98 across all non-public/non-L402 routes when `NIP98_PROTECT_ALL_REST=true`.
func (v *NIP98Verifier) OptionalMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v == nil || v.cfg == nil || !v.cfg.NIP98AuthEnabled {
			// When NIP98_AUTH_ENABLED=false in .env, allow explicit X-Dev-Pubkey in non-hardened dev setups
			if devPK := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Dev-Pubkey"))); nostr.IsValid32ByteHex(devPK) {
				r = r.WithContext(context.WithValue(r.Context(), authedPubkeyKey, devPK))
			}
			next.ServeHTTP(w, r)
			return
		}

		if ExtractNIP98Header(r) != "" {
			pk, err := v.VerifyRequest(r)
			if err != nil {
				writeAuthError(w, http.StatusUnauthorized, err.Error())
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), authedPubkeyKey, pk))
			next.ServeHTTP(w, r)
			return
		}

		if v.cfg.NIP98ProtectAllREST && !isNIP98ExemptPath(r.URL.Path) && !isL402MonetizedPath(r.URL.Path) {
			writeAuthError(w, http.StatusUnauthorized, "NIP-98 authentication required (Authorization: Nostr <base64_kind_27235>)")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// RequireMiddleware enforces NIP-98 authentication on sensitive routes (e.g. /merchant/me/telemetry)
// when `NIP98_AUTH_ENABLED=true`, or falls back to validated `X-Dev-Pubkey` / `?pubkey=` only when explicitly disabled in `.env`.
func (v *NIP98Verifier) RequireMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pk, ok := GetNIP98Pubkey(r.Context()); ok {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authedPubkeyKey, pk)))
			return
		}

		if v != nil && v.cfg != nil && !v.cfg.NIP98AuthEnabled {
			devPK := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Dev-Pubkey")))
			if devPK == "" {
				devPK = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("pubkey")))
			}
			if !nostr.IsValid32ByteHex(devPK) {
				writeAuthError(w, http.StatusBadRequest, "NIP98_AUTH_ENABLED=false: provide valid 64-hex X-Dev-Pubkey header or ?pubkey=")
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authedPubkeyKey, devPK)))
			return
		}

		maxSkew := 60 * time.Second
		var rg *security.ReplayGuard
		if v != nil {
			rg = v.replay
			if v.cfg != nil && v.cfg.NIP98MaxSkew > 0 {
				maxSkew = v.cfg.NIP98MaxSkew
			}
		}

		pk, err := verifyNIP98WithReplay(r, maxSkew, rg)
		if err != nil {
			writeAuthError(w, http.StatusUnauthorized, err.Error())
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authedPubkeyKey, pk)))
	})
}

func (v *NIP98Verifier) VerifyRequest(r *http.Request) (string, error) {
	maxSkew := 60 * time.Second
	var rg *security.ReplayGuard
	if v != nil {
		rg = v.replay
		if v.cfg != nil && v.cfg.NIP98MaxSkew > 0 {
			maxSkew = v.cfg.NIP98MaxSkew
		}
	}
	return verifyNIP98WithReplay(r, maxSkew, rg)
}

// RequireNIP98 provides standalone NIP-98 middleware with default 60s skew and replay protection.
func RequireNIP98(next http.Handler) http.Handler {
	verifier := NewNIP98Verifier(&config.Config{NIP98AuthEnabled: true, NIP98MaxSkew: 60 * time.Second})
	return verifier.RequireMiddleware(next)
}

// VerifyNIP98Request verifies a NIP-98 HTTP request without external state (used by unit callers).
func VerifyNIP98Request(r *http.Request, maxSkew time.Duration) (string, error) {
	return verifyNIP98WithReplay(r, maxSkew, nil)
}

func verifyNIP98WithReplay(r *http.Request, maxSkew time.Duration, replay *security.ReplayGuard) (string, error) {
	hdr := ExtractNIP98Header(r)
	if hdr == "" {
		return "", fmt.Errorf("missing Authorization: Nostr <base64_kind_27235> header")
	}
	b64Part := strings.TrimSpace(strings.TrimPrefix(hdr, "Nostr "))
	if len(b64Part) == 0 || len(b64Part) > maxNIP98TokenB64Len {
		return "", fmt.Errorf("invalid NIP-98 token size")
	}

	rawJSON, err := base64.StdEncoding.DecodeString(b64Part)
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

	if maxSkew <= 0 {
		maxSkew = 60 * time.Second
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
	if err != nil || (parsedU.Scheme != "http" && parsedU.Scheme != "https") ||
		parsedU.Host == "" || r.Host == "" ||
		parsedU.RequestURI() != r.URL.RequestURI() ||
		!canonicalHostMatch(parsedU.Scheme, parsedU.Host, r.Host) {
		return "", fmt.Errorf("NIP-98 URL mismatch")
	}

	// Verify NIP-98 SHA-256 `payload` tag whenever a request body is present or `payload` tag is signed
	payloadTag := ev.Tags.Find("payload")
	if (r.Body != nil && r.Body != http.NoBody) || len(payloadTag) >= 2 {
		var bodyBytes []byte
		if r.Body != nil && r.Body != http.NoBody {
			bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, maxNIP98InspectBodyBytes+1))
			if err != nil {
				return "", fmt.Errorf("failed reading request body for NIP-98 verification")
			}
			if len(bodyBytes) > maxNIP98InspectBodyBytes {
				return "", fmt.Errorf("request body exceeds maximum allowed size")
			}
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}

		if len(bodyBytes) > 0 && len(payloadTag) < 2 {
			return "", fmt.Errorf("NIP-98 payload sha256 tag required when request body is present")
		}
		if len(payloadTag) >= 2 {
			sum := sha256.Sum256(bodyBytes)
			expectedHex := hex.EncodeToString(sum[:])
			providedHex := strings.ToLower(strings.TrimSpace(payloadTag[1]))
			if subtle.ConstantTimeCompare([]byte(expectedHex), []byte(providedHex)) != 1 {
				return "", fmt.Errorf("NIP-98 payload sha256 mismatch")
			}
		}
	}

	// Enforce single-use anti-replay across the full skew window (+15s safety margin)
	if replay != nil {
		if !replay.ClaimOnce(ev.ID.Hex(), maxSkew*2+15*time.Second) {
			return "", fmt.Errorf("NIP-98 token replay detected")
		}
	}

	return ev.PubKey.Hex(), nil
}

// AppGateMiddleware enforces CORS for Conduit's buyer/merchant apps and constant-time X-Conduit-App-Key gating.
// Only genuinely L402-monetized or payment-discovery endpoints bypass app-key gating (never free feed routes!).
func AppGateMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	allowAll := len(cfg.AllowedAppOrigins) == 1 && cfg.AllowedAppOrigins[0] == "*"
	originMap := make(map[string]struct{}, len(cfg.AllowedAppOrigins))
	for _, o := range cfg.AllowedAppOrigins {
		originMap[strings.ToLower(o)] = struct{}{}
	}

	keySlices := make([][]byte, 0, len(cfg.ConduitAppAPIKeys))
	for k := range cfg.ConduitAppAPIKeys {
		keySlices = append(keySlices, []byte(k))
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if allowAll {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Del("Access-Control-Allow-Origin")
				w.Header().Add("Vary", "Origin")
				if origin != "" {
					if _, ok := originMap[strings.ToLower(origin)]; ok {
						w.Header().Set("Access-Control-Allow-Origin", origin)
					}
				}
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, X-Conduit-App-Key, X-Conduit-App-Auth, X-Nostr-Auth, X-Shopper-Country, X-Shopper-Region")
			w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate, Retry-After")

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			if len(keySlices) > 0 && !IsFeedApp(r.Context()) && !isL402MonetizedPath(r.URL.Path) && !isNIP98ExemptPath(r.URL.Path) {
				provided := []byte(strings.TrimSpace(r.Header.Get("X-Conduit-App-Key")))
				matched := false
				for _, expected := range keySlices {
					if subtle.ConstantTimeCompare(expected, provided) == 1 {
						matched = true
					}
				}
				if !matched {
					writeAuthError(w, http.StatusForbidden, "endpoint gated to authorized applications or L402 paid routes")
					return
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}

func canonicalHostMatch(scheme, uHost, reqHost string) bool {
	stripDefaultPort := func(h string) string {
		h = strings.ToLower(strings.TrimSpace(h))
		switch scheme {
		case "https":
			return strings.TrimSuffix(h, ":443")
		case "http":
			return strings.TrimSuffix(h, ":80")
		default:
			return h
		}
	}
	return stripDefaultPort(uHost) == stripDefaultPort(reqHost)
}

func isL402MonetizedPath(p string) bool {
	return strings.HasPrefix(p, "/api/v1/pro/") ||
		strings.HasPrefix(p, "/api/v1/feeds/custom/") ||
		p == "/api/v1/subscriptions/upgrade" ||
		p == "/api/v1/placements/boost" ||
		strings.HasPrefix(p, "/api/v1/payments/status/")
}

func isNIP98ExemptPath(p string) bool {
	return p == "/api/v1/health" ||
		p == "/api/v1/payments/discovery" ||
		p == "/api/v1/payments/ruleset" ||
		p == "/api/v1/webhooks/lnbits"
}

func writeAuthError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
