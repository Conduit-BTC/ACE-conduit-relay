package payments

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"fiatjaf.com/nostr"
)

type LNBitsProvider struct {
	BaseURL       string
	InvoiceAPIKey string
	HTTPClient    *http.Client
}

func (l *LNBitsProvider) ProviderName() string { return "lnbits" }

func (l *LNBitsProvider) client() *http.Client {
	if l.HTTPClient != nil {
		return l.HTTPClient
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (l *LNBitsProvider) CreateInvoice(ctx context.Context, amountSats int64, memo string, expirySec int) (*InvoiceResult, error) {
	if l.BaseURL == "" || l.InvoiceAPIKey == "" {
		return nil, fmt.Errorf("LNBITS_URL and LNBITS_INVOICE_KEY are required")
	}
	if amountSats <= 0 {
		return nil, fmt.Errorf("invoice amount must be positive")
	}
	if expirySec <= 0 {
		expirySec = 900
	}

	payload, _ := json.Marshal(map[string]any{
		"out":    false,
		"amount": amountSats,
		"memo":   memo,
		"expiry": expirySec,
	})

	u := strings.TrimRight(l.BaseURL, "/") + "/api/v1/payments"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", l.InvoiceAPIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := l.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("lnbits create invoice request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("lnbits returned HTTP %d", resp.StatusCode)
	}

	var res struct {
		PaymentHash    string `json:"payment_hash"`
		PaymentRequest string `json:"payment_request"`
		Bolt11         string `json:"bolt11"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&res); err != nil {
		return nil, fmt.Errorf("decode lnbits response: %w", err)
	}
	bolt11 := res.PaymentRequest
	if bolt11 == "" {
		bolt11 = res.Bolt11
	}
	hashLower := strings.ToLower(strings.TrimSpace(res.PaymentHash))
	if bolt11 == "" || !nostr.IsValid32ByteHex(hashLower) {
		return nil, fmt.Errorf("lnbits response missing valid bolt11 or 64-hex payment_hash")
	}

	return &InvoiceResult{
		Bolt11:      bolt11,
		PaymentHash: hashLower,
		ExpiresAt:   time.Now().Unix() + int64(expirySec),
	}, nil
}

func (l *LNBitsProvider) LookupInvoice(ctx context.Context, paymentHash string) (*InvoiceStatus, error) {
	if l.BaseURL == "" || l.InvoiceAPIKey == "" {
		return nil, fmt.Errorf("LNBITS_URL and LNBITS_INVOICE_KEY are required")
	}
	hashLower := strings.ToLower(strings.TrimSpace(paymentHash))
	if !nostr.IsValid32ByteHex(hashLower) {
		return nil, fmt.Errorf("invalid 64-hex payment_hash")
	}

	u := fmt.Sprintf("%s/api/v1/payments/%s", strings.TrimRight(l.BaseURL, "/"), hashLower)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", l.InvoiceAPIKey)

	resp, err := l.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("lnbits lookup returned HTTP %d", resp.StatusCode)
	}

	var res struct {
		Paid     bool   `json:"paid"`
		Preimage string `json:"preimage"`
		Details  struct {
			Amount int64 `json:"amount"` // msats in LNBits
		} `json:"details"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&res); err != nil {
		return nil, err
	}

	preimageLower := strings.ToLower(strings.TrimSpace(res.Preimage))
	if preimageLower != "" && !VerifyPreimageMatchesHash(preimageLower, hashLower) {
		return nil, fmt.Errorf("lnbits returned preimage that does not hash to payment_hash")
	}

	return &InvoiceStatus{
		Settled:     res.Paid,
		Preimage:    preimageLower,
		AmountSats:  res.Details.Amount / 1000,
		PaymentHash: hashLower,
	}, nil
}

func VerifyPreimageMatchesHash(preimageHex, paymentHashHex string) bool {
	preBytes, err := hex.DecodeString(strings.TrimSpace(preimageHex))
	if err != nil || len(preBytes) != 32 {
		return false
	}
	sum := sha256.Sum256(preBytes)
	computed := hex.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(strings.ToLower(strings.TrimSpace(paymentHashHex)))) == 1
}

func VerifyWebhookSecret(expected, provided string) bool {
	if len(strings.TrimSpace(expected)) < 12 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}
