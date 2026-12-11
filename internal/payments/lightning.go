package payments

import (
	"context"
	"fmt"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
)

type InvoiceResult struct {
	Bolt11      string `json:"bolt11"`
	PaymentHash string `json:"payment_hash"`
	ExpiresAt   int64  `json:"expires_at,omitempty"`
}

type InvoiceStatus struct {
	Settled     bool   `json:"settled"`
	Preimage    string `json:"preimage,omitempty"`
	AmountSats  int64  `json:"amount_sats,omitempty"`
	PaymentHash string `json:"payment_hash"`
}

type LightningBackend interface {
	ProviderName() string
	CreateInvoice(ctx context.Context, amountSats int64, memo string, expirySec int) (*InvoiceResult, error)
	LookupInvoice(ctx context.Context, paymentHash string) (*InvoiceStatus, error)
}

func NewLightningBackend(cfg *config.Config) (LightningBackend, error) {
	switch cfg.LightningProvider {
	case "nwc":
		if cfg.NWCURI == "" {
			return nil, fmt.Errorf("LIGHTNING_PROVIDER=nwc requires NWC_URI in .env")
		}
		return NewNWCProvider(cfg.NWCURI)
	case "lnbits", "":
		return &LNBitsProvider{
			BaseURL:       cfg.LNBitsURL,
			InvoiceAPIKey: cfg.LNBitsInvoiceKey,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported LIGHTNING_PROVIDER %q (expected 'lnbits' or 'nwc')", cfg.LightningProvider)
	}
}
