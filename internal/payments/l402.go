package payments

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/conduit-market/newrelay/internal/config"
	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/macaroon.v2"
)

type l402CtxKey string

const settledHashCtxKey l402CtxKey = "l402_payment_hash"

func GetSettledPaymentHash(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(settledHashCtxKey).(string)
	return v, ok && v != ""
}

type L402Service struct {
	cfg     *config.Config
	db      *pgxpool.Pool
	backend LightningBackend
}

func NewL402Service(cfg *config.Config, db *pgxpool.Pool, backend LightningBackend) *L402Service {
	return &L402Service{cfg: cfg, db: db, backend: backend}
}

func (s *L402Service) Backend() LightningBackend { return s.backend }

type ChallengeBundle struct {
	MacaroonB64 string `json:"macaroon"`
	Bolt11      string `json:"invoice"`
	PaymentHash string `json:"payment_hash"`
	AmountSats  int64  `json:"amount_sats"`
	Capability  string `json:"capability"`
	ExpiresAt   int64  `json:"expires_at"`
}

// MintChallenge creates a BOLT11 invoice via LNBits/NWC, binds a root-signed Macaroon with
// capability + expiry first-party caveats, and records the challenge in Supabase.
func (s *L402Service) MintChallenge(
	ctx context.Context,
	rail string,
	capability string,
	amountSats int64,
	payerPubkey string,
	requestEventID string,
	invocationHash string,
) (*ChallengeBundle, error) {
	if s.cfg.L402SecretKey == "" {
		return nil, fmt.Errorf("L402_SECRET_KEY is not configured")
	}

	ttlSec := int(s.cfg.L402InvoiceTTL.Seconds())
	if ttlSec <= 0 {
		ttlSec = 900
	}

	inv, err := s.backend.CreateInvoice(ctx, amountSats, "Conduit: "+capability, ttlSec)
	if err != nil {
		return nil, err
	}

	expUnix := time.Now().Unix() + int64(ttlSec)
	mac, err := macaroon.New([]byte(s.cfg.L402SecretKey), []byte(inv.PaymentHash), "conduit-relay", macaroon.LatestVersion)
	if err != nil {
		return nil, fmt.Errorf("mint macaroon: %w", err)
	}
	_ = mac.AddFirstPartyCaveat([]byte("capability = " + capability))
	_ = mac.AddFirstPartyCaveat([]byte(fmt.Sprintf("expires_at = %d", expUnix)))

	macBytes, err := mac.MarshalBinary()
	if err != nil {
		return nil, err
	}
	macB64 := base64.StdEncoding.EncodeToString(macBytes)

	if s.db != nil {
		var payerPtr *string
		if payerPubkey != "" {
			_, _ = s.db.Exec(ctx, `INSERT INTO public.profiles (pubkey) VALUES ($1) ON CONFLICT DO NOTHING`, payerPubkey)
			payerPtr = &payerPubkey
		}
		var reqEvPtr, invHashPtr *string
		if requestEventID != "" {
			reqEvPtr = &requestEventID
		}
		if invocationHash != "" {
			invHashPtr = &invocationHash
		}

		_, err = s.db.Exec(ctx, `
			INSERT INTO public.payment_challenges (
				payment_hash, macaroon_id, rail, provider, payer_pubkey, capability,
				amount_sats, bolt11_invoice, status, request_event_id, invocation_hash, expires_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, $10, to_timestamp($11))
			ON CONFLICT (payment_hash) DO NOTHING`,
			inv.PaymentHash, inv.PaymentHash, rail, s.backend.ProviderName(), payerPtr,
			capability, amountSats, inv.Bolt11, reqEvPtr, invHashPtr, expUnix,
		)
		if err != nil {
			return nil, fmt.Errorf("persist payment challenge: %w", err)
		}
	}

	return &ChallengeBundle{
		MacaroonB64: macB64,
		Bolt11:      inv.Bolt11,
		PaymentHash: inv.PaymentHash,
		AmountSats:  amountSats,
		Capability:  capability,
		ExpiresAt:   expUnix,
	}, nil
}

// VerifyL402Token validates `Authorization: L402 <macaroon_b64>:<preimage_hex>` (and LSAT alias),
// verifying HMAC signature, caveats (`capability`, `expires_at`), and SHA256(preimage) == payment_hash.
func (s *L402Service) VerifyL402Token(ctx context.Context, rawToken string, expectedCapability string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(rawToken), ":", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("expected <base64_macaroon>:<hex_preimage>")
	}

	macBytes, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("invalid base64 macaroon")
	}
	preimageBytes, err := hex.DecodeString(parts[1])
	if err != nil || len(preimageBytes) != 32 {
		return "", fmt.Errorf("invalid 32-byte hex preimage")
	}

	var mac macaroon.Macaroon
	if err := mac.UnmarshalBinary(macBytes); err != nil {
		return "", fmt.Errorf("unmarshal macaroon failed")
	}

	sum := sha256.Sum256(preimageBytes)
	computedHash := hex.EncodeToString(sum[:])
	paymentHash := strings.ToLower(string(mac.Id()))
	if computedHash != paymentHash {
		return "", fmt.Errorf("preimage does not match macaroon payment_hash")
	}

	err = mac.Verify([]byte(s.cfg.L402SecretKey), func(caveat string) error {
		switch {
		case strings.HasPrefix(caveat, "capability = "):
			got := strings.TrimPrefix(caveat, "capability = ")
			if expectedCapability != "" && got != expectedCapability {
				return fmt.Errorf("capability mismatch: token scoped to %q, endpoint requires %q", got, expectedCapability)
			}
		case strings.HasPrefix(caveat, "expires_at = "):
			expStr := strings.TrimPrefix(caveat, "expires_at = ")
			expTS, err := strconv.ParseInt(expStr, 10, 64)
			if err != nil || time.Now().Unix() > expTS {
				return fmt.Errorf("macaroon expired")
			}
		default:
			return fmt.Errorf("unrecognized caveat: %s", caveat)
		}
		return nil
	}, nil)
	if err != nil {
		return "", err
	}

	if s.db != nil {
		var currentStatus string
		err := s.db.QueryRow(ctx, `SELECT status FROM public.payment_challenges WHERE payment_hash = $1`, paymentHash).Scan(&currentStatus)
		if err == nil && currentStatus == "consumed" {
			return "", fmt.Errorf("L402 token already consumed")
		}
		_, _ = s.db.Exec(ctx, `
			UPDATE public.payment_challenges
			SET status = 'settled', preimage = $2, settled_at = COALESCE(settled_at, NOW())
			WHERE payment_hash = $1 AND status = 'pending'`,
			paymentHash, hex.EncodeToString(preimageBytes),
		)
	}

	return paymentHash, nil
}

// CheckOrPollSettlement checks Supabase first, and if still pending, queries LNBits/NWC LookupInvoice.
func (s *L402Service) CheckOrPollSettlement(ctx context.Context, paymentHash string) (*InvoiceStatus, error) {
	paymentHash = strings.ToLower(strings.TrimSpace(paymentHash))
	if s.db != nil {
		var status string
		var preimage *string
		var amountSats int64
		err := s.db.QueryRow(ctx, `
			SELECT status, preimage, amount_sats
			FROM public.payment_challenges
			WHERE payment_hash = $1`, paymentHash).Scan(&status, &preimage, &amountSats)
		if err == nil && (status == "settled" || status == "consumed") {
			pi := ""
			if preimage != nil {
				pi = *preimage
			}
			return &InvoiceStatus{
				Settled:     true,
				Preimage:    pi,
				AmountSats:  amountSats,
				PaymentHash: paymentHash,
			}, nil
		}
	}

	liveStatus, err := s.backend.LookupInvoice(ctx, paymentHash)
	if err != nil {
		return nil, err
	}
	if liveStatus.Settled && s.db != nil {
		_, _ = s.db.Exec(ctx, `
			UPDATE public.payment_challenges
			SET status = 'settled', preimage = NULLIF($2, ''), settled_at = COALESCE(settled_at, NOW())
			WHERE payment_hash = $1 AND status = 'pending'`,
			paymentHash, liveStatus.Preimage,
		)
	}
	return liveStatus, nil
}

// RequirePayment is HTTP middleware implementing the L402 specification:
// returns HTTP 402 Payment Required + WWW-Authenticate: L402 macaroon="...", invoice="..." when unpaid.
func (s *L402Service) RequirePayment(amountSats int64, capability string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
			var rawToken string
			if strings.HasPrefix(authHdr, "L402 ") {
				rawToken = strings.TrimPrefix(authHdr, "L402 ")
			} else if strings.HasPrefix(authHdr, "LSAT ") {
				rawToken = strings.TrimPrefix(authHdr, "LSAT ")
			}

			if rawToken != "" {
				paymentHash, err := s.VerifyL402Token(r.Context(), rawToken, capability)
				if err != nil {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid L402 token: " + err.Error()})
					return
				}
				ctx := context.WithValue(r.Context(), settledHashCtxKey, paymentHash)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			payerPubkey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("pubkey")))
			bundle, err := s.MintChallenge(r.Context(), "l402", capability, amountSats, payerPubkey, "", "")
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "payment rail unavailable: " + err.Error()})
				return
			}

			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`L402 macaroon="%s", invoice="%s"`, bundle.MacaroonB64, bundle.Bolt11))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPaymentRequired)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":       "payment_required",
				"rail":         "L402",
				"provider":     s.backend.ProviderName(),
				"capability":   bundle.Capability,
				"amount_sats":  bundle.AmountSats,
				"payment_hash": bundle.PaymentHash,
				"invoice":      bundle.Bolt11,
				"macaroon":     bundle.MacaroonB64,
				"expires_at":   bundle.ExpiresAt,
			})
		})
	}
}
