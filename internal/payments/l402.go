package payments

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/auth"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/macaroon.v2"
)

var (
	ErrInvalidPaymentHash      = errors.New("invalid 64-hex payment_hash")
	ErrUnknownPaymentChallenge = errors.New("unknown payment challenge")
)

type l402CtxKey string

const (
	settledHashCtxKey l402CtxKey = "l402_payment_hash"
	boundPubkeyCtxKey l402CtxKey = "l402_bound_pubkey"
)

const placeholderL402Secret = "replace_with_64_char_random_hex_secret_before_deploying_to_prod"

func GetSettledPaymentHash(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(settledHashCtxKey).(string)
	return v, ok && v != ""
}

func GetBoundPayerPubkey(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(boundPubkeyCtxKey).(string)
	return v, ok && v != ""
}

func IsWeakL402Secret(secret string) bool {
	trimmed := strings.TrimSpace(secret)
	if len(trimmed) < 32 || strings.EqualFold(trimmed, placeholderL402Secret) {
		return true
	}
	allSame := true
	for i := 1; i < len(trimmed); i++ {
		if trimmed[i] != trimmed[0] {
			allSame = false
			break
		}
	}
	return allSame
}

type L402Service struct {
	cfg         *config.Config
	db          *pgxpool.Pool
	backend     LightningBackend
	ipExt       *security.IPExtractor
	mintLimiter *security.RateLimiter
	memConsumed *security.ReplayGuard
}

func NewL402Service(cfg *config.Config, db *pgxpool.Pool, backend LightningBackend) *L402Service {
	perMin := 12
	if cfg != nil && cfg.PaymentRateLimitPerMin > 0 {
		perMin = cfg.PaymentRateLimitPerMin
	}
	var cidrs []string
	if cfg != nil {
		cidrs = cfg.TrustedProxyCIDRs
	}
	return &L402Service{
		cfg:         cfg,
		db:          db,
		backend:     backend,
		ipExt:       security.NewIPExtractor(cidrs),
		mintLimiter: security.NewRateLimiter(perMin, max(3, perMin/3)),
		memConsumed: security.NewReplayGuard(32768),
	}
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

func (s *L402Service) buildSignedMacaroon(paymentHash, capability string, amountSats, expUnix int64, payerPubkey string) (string, error) {
	mac, err := macaroon.New([]byte(s.cfg.L402SecretKey), []byte(strings.ToLower(paymentHash)), "ace-relay", macaroon.LatestVersion)
	if err != nil {
		return "", fmt.Errorf("mint macaroon: %w", err)
	}
	_ = mac.AddFirstPartyCaveat([]byte("capability = " + capability))
	_ = mac.AddFirstPartyCaveat([]byte(fmt.Sprintf("amount_sats = %d", amountSats)))
	_ = mac.AddFirstPartyCaveat([]byte(fmt.Sprintf("expires_at = %d", expUnix)))
	if payerPubkey != "" {
		_ = mac.AddFirstPartyCaveat([]byte("pubkey = " + payerPubkey))
	}
	macBytes, err := mac.MarshalBinary()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(macBytes), nil
}

// MintChallenge creates a BOLT11 invoice via LNBits/NWC, binds a root-signed Macaroon with
// capability + amount + expiry + optional pubkey caveats, and records the challenge in Supabase.
func (s *L402Service) MintChallenge(
	ctx context.Context,
	rail string,
	capability string,
	amountSats int64,
	payerPubkey string,
	requestEventID string,
	invocationHash string,
) (*ChallengeBundle, error) {
	return s.MintChallengeWithActor(ctx, rail, capability, amountSats, payerPubkey, requestEventID, invocationHash, "")
}

func (s *L402Service) MintChallengeWithActor(
	ctx context.Context,
	rail string,
	capability string,
	amountSats int64,
	payerPubkey string,
	requestEventID string,
	invocationHash string,
	actorIP string,
) (*ChallengeBundle, error) {
	if IsWeakL402Secret(s.cfg.L402SecretKey) {
		return nil, fmt.Errorf("L402_SECRET_KEY is missing or weak (must be >=32 random chars and not the example placeholder)")
	}
	if amountSats <= 0 {
		return nil, fmt.Errorf("amountSats must be positive")
	}

	payerPubkey = strings.ToLower(strings.TrimSpace(payerPubkey))
	if payerPubkey != "" && !nostr.IsValid32ByteHex(payerPubkey) {
		return nil, fmt.Errorf("invalid 64-hex payer pubkey")
	}

	rateKey := actorIP
	if rateKey == "" {
		rateKey = payerPubkey
	}
	if rateKey != "" && !s.mintLimiter.Allow("mint:"+rateKey) {
		return nil, fmt.Errorf("invoice creation rate limit exceeded; retry shortly")
	}

	// Reuse unexpired pending invoice for the exact same (payer_pubkey, capability, invocation_hash)
	// and cap maximum concurrent pending invoices per pubkey to prevent wallet channel exhaustion.
	if s.db != nil && payerPubkey != "" {
		var existHash, existBolt11 string
		var existExp time.Time
		err := s.db.QueryRow(ctx, `
			SELECT payment_hash, bolt11_invoice, expires_at
			FROM public.payment_challenges
			WHERE payer_pubkey = $1
			  AND capability = $2
			  AND amount_sats = $3
			  AND COALESCE(invocation_hash, '') = $4
			  AND status = 'pending'
			  AND expires_at > NOW() + INTERVAL '60 seconds'
			ORDER BY created_at DESC LIMIT 1`,
			payerPubkey, capability, amountSats, invocationHash,
		).Scan(&existHash, &existBolt11, &existExp)
		if err == nil && existHash != "" {
			macB64, mErr := s.buildSignedMacaroon(existHash, capability, amountSats, existExp.Unix(), payerPubkey)
			if mErr == nil {
				return &ChallengeBundle{
					MacaroonB64: macB64,
					Bolt11:      existBolt11,
					PaymentHash: existHash,
					AmountSats:  amountSats,
					Capability:  capability,
					ExpiresAt:   existExp.Unix(),
				}, nil
			}
		}

		maxPending := 5
		if s.cfg.MaxPendingChallengesPerActor > 0 {
			maxPending = s.cfg.MaxPendingChallengesPerActor
		}
		var pendingCount int
		_ = s.db.QueryRow(ctx, `
			SELECT COUNT(*) FROM public.payment_challenges
			WHERE payer_pubkey = $1 AND status = 'pending' AND expires_at > NOW()`,
			payerPubkey).Scan(&pendingCount)
		if pendingCount >= maxPending {
			return nil, fmt.Errorf("too many unpaid pending invoices (%d); pay or wait for expiry", pendingCount)
		}
	}

	ttlSec := int(s.cfg.L402InvoiceTTL.Seconds())
	if ttlSec <= 0 {
		ttlSec = 900
	}

	inv, err := s.backend.CreateInvoice(ctx, amountSats, "ACE Relay: "+capability, ttlSec)
	if err != nil {
		return nil, err
	}

	expUnix := time.Now().Unix() + int64(ttlSec)
	macB64, err := s.buildSignedMacaroon(inv.PaymentHash, capability, amountSats, expUnix, payerPubkey)
	if err != nil {
		return nil, err
	}

	if s.db != nil {
		var payerPtr *string
		if payerPubkey != "" {
			_, _ = s.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
				payerPubkey, s.cfg.JourneymanTierListingCap)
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

// ExtractL402AuthorizationToken extracts `<macaroon_b64>:<preimage_hex>` from an Authorization L402/LSAT header.
func ExtractL402AuthorizationToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(authHdr, "L402 ") {
		return strings.TrimSpace(strings.TrimPrefix(authHdr, "L402 "))
	}
	if strings.HasPrefix(authHdr, "LSAT ") {
		return strings.TrimSpace(strings.TrimPrefix(authHdr, "LSAT "))
	}
	return ""
}

// PeekMacaroonPubkey inspects an unconsumed `<macaroon_b64>:<preimage_hex>` token to read any `pubkey = <hex>`
// caveat without mutating ledger state, allowing handlers to resolve target pubkey before consuming payment.
func PeekMacaroonPubkey(rawToken string) string {
	parts := strings.SplitN(strings.TrimSpace(rawToken), ":", 2)
	if len(parts) == 0 || parts[0] == "" || len(parts[0]) > 8192 {
		return ""
	}
	macBytes, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		return ""
	}
	var mac macaroon.Macaroon
	if err := mac.UnmarshalBinary(macBytes); err != nil {
		return ""
	}
	for _, cav := range mac.Caveats() {
		s := string(cav.Id)
		if strings.HasPrefix(s, "pubkey = ") {
			pk := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s, "pubkey = ")))
			if nostr.IsValid32ByteHex(pk) {
				return pk
			}
		}
	}
	return ""
}

// VerifyL402Token validates and atomically consumes a single-use L402 token.
func (s *L402Service) VerifyL402Token(ctx context.Context, rawToken string, expectedCapability string) (string, error) {
	hash, _, err := s.VerifyAndConsumeL402TokenForActor(ctx, rawToken, expectedCapability, 0, "")
	return hash, err
}

// VerifyAndConsumeL402Token validates `<macaroon_b64>:<preimage_hex>`, verifying HMAC signature,
// first-party caveats (`capability`, `amount_sats`, `expires_at`, `pubkey`), constant-time
// `SHA256(preimage) == payment_hash`, and atomically transitions the DB ledger row to `consumed`
// in a single row-locked statement (preventing double-spend, unminted hash forgery, and cross-endpoint downgrade).
func (s *L402Service) VerifyAndConsumeL402Token(
	ctx context.Context,
	rawToken string,
	expectedCapability string,
	minAmountSats int64,
) (paymentHash string, boundPubkey string, err error) {
	return s.VerifyAndConsumeL402TokenForActor(ctx, rawToken, expectedCapability, minAmountSats, "")
}

// VerifyAndConsumeL402TokenForActor additionally enforces that any macaroon/ledger `pubkey` binding
// matches `requiredPubkey` BEFORE consuming the token so pubkey mismatches never burn valid payments.
func (s *L402Service) VerifyAndConsumeL402TokenForActor(
	ctx context.Context,
	rawToken string,
	expectedCapability string,
	minAmountSats int64,
	requiredPubkey string,
) (paymentHash string, boundPubkey string, err error) {
	if IsWeakL402Secret(s.cfg.L402SecretKey) {
		return "", "", fmt.Errorf("L402_SECRET_KEY is not securely configured")
	}
	requiredPubkey = strings.ToLower(strings.TrimSpace(requiredPubkey))
	if requiredPubkey != "" && !nostr.IsValid32ByteHex(requiredPubkey) {
		return "", "", fmt.Errorf("invalid 64-hex required pubkey")
	}

	trimmed := strings.TrimSpace(rawToken)
	if len(trimmed) == 0 || len(trimmed) > 8192 {
		return "", "", fmt.Errorf("invalid L402 token length")
	}

	parts := strings.SplitN(trimmed, ":", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("expected <base64_macaroon>:<hex_preimage>")
	}

	macBytes, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", fmt.Errorf("invalid base64 macaroon")
	}
	preimageHex := strings.ToLower(strings.TrimSpace(parts[1]))

	var mac macaroon.Macaroon
	if err := mac.UnmarshalBinary(macBytes); err != nil {
		return "", "", fmt.Errorf("unmarshal macaroon failed")
	}

	paymentHash = strings.ToLower(strings.TrimSpace(string(mac.Id())))
	if !nostr.IsValid32ByteHex(paymentHash) {
		return "", "", fmt.Errorf("invalid macaroon payment_hash identifier")
	}
	if !VerifyPreimageMatchesHash(preimageHex, paymentHash) {
		return "", "", fmt.Errorf("preimage does not match macaroon payment_hash")
	}

	var hasCapability, hasExpires bool
	err = mac.Verify([]byte(s.cfg.L402SecretKey), func(caveat string) error {
		switch {
		case strings.HasPrefix(caveat, "capability = "):
			hasCapability = true
			got := strings.TrimPrefix(caveat, "capability = ")
			if expectedCapability != "" && subtle.ConstantTimeCompare([]byte(got), []byte(expectedCapability)) != 1 {
				return fmt.Errorf("capability mismatch: token scoped to %q, endpoint requires %q", got, expectedCapability)
			}
		case strings.HasPrefix(caveat, "amount_sats = "):
			amtStr := strings.TrimPrefix(caveat, "amount_sats = ")
			amt, aErr := strconv.ParseInt(amtStr, 10, 64)
			if aErr != nil || amt < minAmountSats {
				return fmt.Errorf("insufficient macaroon amount caveat")
			}
		case strings.HasPrefix(caveat, "expires_at = "):
			hasExpires = true
			expStr := strings.TrimPrefix(caveat, "expires_at = ")
			expTS, eErr := strconv.ParseInt(expStr, 10, 64)
			if eErr != nil || time.Now().Unix() > expTS {
				return fmt.Errorf("macaroon expired")
			}
		case strings.HasPrefix(caveat, "pubkey = "):
			pk := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(caveat, "pubkey = ")))
			if !nostr.IsValid32ByteHex(pk) {
				return fmt.Errorf("invalid pubkey caveat")
			}
			boundPubkey = pk
		default:
			return fmt.Errorf("unrecognized caveat: %s", caveat)
		}
		return nil
	}, nil)
	if err != nil {
		return "", "", err
	}
	if !hasCapability || !hasExpires {
		return "", "", fmt.Errorf("macaroon missing mandatory capability or expiry caveat")
	}
	if requiredPubkey != "" && boundPubkey != "" && boundPubkey != requiredPubkey {
		return "", "", fmt.Errorf("target pubkey does not match macaroon-bound payer pubkey")
	}

	if s.db != nil {
		if requiredPubkey != "" {
			_, _ = s.db.Exec(ctx, `INSERT INTO public.profiles (pubkey, active_listing_cap) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
				requiredPubkey, s.cfg.JourneymanTierListingCap)
		}
		var dbPayer string
		err = s.db.QueryRow(ctx, `
			UPDATE public.payment_challenges
			SET status = 'consumed',
			    preimage = $2,
			    settled_at = COALESCE(settled_at, NOW()),
			    consumed_at = NOW(),
			    payer_pubkey = COALESCE(NULLIF(payer_pubkey, ''), NULLIF($5, ''))
			WHERE payment_hash = $1
			  AND ($3 = '' OR capability = $3)
			  AND amount_sats >= $4
			  AND ($5 = '' OR payer_pubkey IS NULL OR payer_pubkey = '' OR payer_pubkey = $5)
			  AND expires_at > NOW()
			  AND status IN ('pending', 'settled')
			RETURNING COALESCE(payer_pubkey, '')`,
			paymentHash, preimageHex, expectedCapability, minAmountSats, requiredPubkey,
		).Scan(&dbPayer)
		if err != nil {
			return "", "", fmt.Errorf("L402 token already consumed, expired, pubkey-mismatched, or unknown to ledger")
		}
		if boundPubkey == "" && dbPayer != "" {
			boundPubkey = dbPayer
		}
	} else {
		if !s.memConsumed.ClaimOnce(paymentHash, 24*time.Hour) {
			return "", "", fmt.Errorf("L402 token already consumed")
		}
	}

	return paymentHash, boundPubkey, nil
}

// CheckOrPollSettlement checks Supabase first, and if still pending on a known challenge, queries LNBits/NWC LookupInvoice.
func (s *L402Service) CheckOrPollSettlement(ctx context.Context, paymentHash string) (*InvoiceStatus, error) {
	paymentHash = strings.ToLower(strings.TrimSpace(paymentHash))
	if !nostr.IsValid32ByteHex(paymentHash) {
		return nil, ErrInvalidPaymentHash
	}

	var expectedAmountSats int64
	if s.db != nil {
		var status string
		var preimage *string
		err := s.db.QueryRow(ctx, `
			SELECT status, preimage, amount_sats
			FROM public.payment_challenges
			WHERE payment_hash = $1`, paymentHash).Scan(&status, &preimage, &expectedAmountSats)
		if err != nil {
			// Refuse to poll upstream Lightning wallet for unknown hashes (prevents wallet enumeration!)
			return nil, ErrUnknownPaymentChallenge
		}
		if status == "settled" || status == "consumed" {
			pi := ""
			if preimage != nil {
				pi = *preimage
			}
			return &InvoiceStatus{
				Settled:     true,
				Preimage:    pi,
				AmountSats:  expectedAmountSats,
				PaymentHash: paymentHash,
			}, nil
		}
	}

	liveStatus, err := s.backend.LookupInvoice(ctx, paymentHash)
	if err != nil {
		return nil, err
	}
	if liveStatus.Settled && expectedAmountSats > 0 && liveStatus.AmountSats > 0 && liveStatus.AmountSats < expectedAmountSats {
		return nil, fmt.Errorf("settled amount (%d sats) below challenge requirement (%d sats)", liveStatus.AmountSats, expectedAmountSats)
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

// RequirePayment is HTTP middleware implementing hardened single-use L402 gating:
// returns HTTP 402 Payment Required + WWW-Authenticate: L402 macaroon="...", invoice="..." when unpaid.
func (s *L402Service) RequirePayment(amountSats int64, capability string) func(http.Handler) http.Handler {
	return s.RequirePaymentForActor(amountSats, capability, "")
}

// RequirePaymentForActor binds challenges and verifies redemptions against an already-validated
// target `requiredPubkey` (when non-empty) so invalid requests never mint or burn paid L402 tokens.
func (s *L402Service) RequirePaymentForActor(amountSats int64, capability string, requiredPubkey string) func(http.Handler) http.Handler {
	requiredPubkey = strings.ToLower(strings.TrimSpace(requiredPubkey))
	isSubscriptionUpgrade := strings.HasPrefix(capability, "subscription_")

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawToken := ExtractL402AuthorizationToken(r)

			if rawToken != "" {
				nip98PK, hasNIP98 := auth.GetNIP98Pubkey(r.Context())
				if s.cfg.NIP98AuthEnabled && s.cfg.NIP98RequireOnUpgrade && isSubscriptionUpgrade && !hasNIP98 {
					writePaymentError(w, http.StatusUnauthorized, "NIP-98 proof required alongside L402 upgrade (provide X-Nostr-Auth: Nostr <base64>)")
					return
				}
				actorPK := requiredPubkey
				if hasNIP98 {
					if actorPK != "" && actorPK != nip98PK {
						writePaymentError(w, http.StatusForbidden, "target pubkey does not match NIP-98 authenticated pubkey")
						return
					}
					if actorPK == "" {
						actorPK = nip98PK
					}
				}

				paymentHash, boundPK, err := s.VerifyAndConsumeL402TokenForActor(r.Context(), rawToken, capability, amountSats, actorPK)
				if err != nil {
					writePaymentError(w, http.StatusUnauthorized, "invalid L402 token: "+err.Error())
					return
				}
				ctx := context.WithValue(r.Context(), settledHashCtxKey, paymentHash)
				if boundPK != "" {
					ctx = context.WithValue(ctx, boundPubkeyCtxKey, boundPK)
				} else if actorPK != "" {
					ctx = context.WithValue(ctx, boundPubkeyCtxKey, actorPK)
				}
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// Extract & validate optional payer pubkey from NIP-98 context, explicit requiredPubkey, query, or small JSON body
			payerPubkey, hasNIP98 := auth.GetNIP98Pubkey(r.Context())
			if s.cfg.NIP98AuthEnabled && s.cfg.NIP98RequireOnUpgrade && isSubscriptionUpgrade && !hasNIP98 {
				writePaymentError(w, http.StatusUnauthorized, "NIP-98 authentication required to request subscription upgrade invoice")
				return
			}

			if requiredPubkey != "" {
				if hasNIP98 && payerPubkey != requiredPubkey {
					writePaymentError(w, http.StatusForbidden, "NIP-98 authenticated pubkey does not match target pubkey")
					return
				}
				payerPubkey = requiredPubkey
			} else if qPK := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("pubkey"))); qPK != "" {
				if !nostr.IsValid32ByteHex(qPK) {
					writePaymentError(w, http.StatusBadRequest, "invalid 64-hex pubkey parameter")
					return
				}
				if hasNIP98 && payerPubkey != qPK {
					writePaymentError(w, http.StatusForbidden, "NIP-98 authenticated pubkey does not match target pubkey")
					return
				}
				payerPubkey = qPK
			} else if payerPubkey == "" && r.Body != nil && r.Method == http.MethodPost {
				bodyBytes, bErr := io.ReadAll(io.LimitReader(r.Body, 16*1024))
				if bErr == nil && len(bodyBytes) > 0 {
					r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					var tmp struct {
						Pubkey string `json:"pubkey"`
					}
					if json.Unmarshal(bodyBytes, &tmp) == nil && nostr.IsValid32ByteHex(strings.TrimSpace(tmp.Pubkey)) {
						payerPubkey = strings.ToLower(strings.TrimSpace(tmp.Pubkey))
					}
				}
			}

			actorIP := s.ipExt.ClientIP(r)
			bundle, err := s.MintChallengeWithActor(r.Context(), "l402", capability, amountSats, payerPubkey, "", "", actorIP)
			if err != nil {
				status := http.StatusBadGateway
				if strings.Contains(err.Error(), "rate limit") || strings.Contains(err.Error(), "too many unpaid") {
					status = http.StatusTooManyRequests
				}
				writePaymentError(w, status, err.Error())
				return
			}

			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`L402 macaroon="%s", invoice="%s"`, bundle.MacaroonB64, bundle.Bolt11))
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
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

func writePaymentError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
