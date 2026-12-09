package config

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	Port                         string
	RelayServiceURL              string
	RelayName                    string
	RelayDescription             string
	RelayPubkey                  string
	RelayPrivkey                 string
	AllowedAppOrigins            []string
	ConduitAppAPIKeys            map[string]struct{}
	DatabaseURL                  string
	DBPoolMode                   string
	DBMaxConns                   int32
	ConduitRootObserverPubkey    string
	BrainstormSearchRelays       []string
	BrainstormNIP85Relays        []string
	BrainstormTagRelays          []string
	BrainstormTrustedSigners     []string
	BrainstormSyncInterval       time.Duration
	BrainstormCategoryPreloadInt time.Duration
	BrainstormCacheTTL           time.Duration
	BrainstormStaleTTL           time.Duration
	BrainstormTimeout            time.Duration
	MinPublishWoT                float64
	MinDiscoverWoT               float64
	NIP42GiftWrapMode            string
	BlockedKeywords              []string
	FreeTierListingCap           int
	ProTierListingCap            int
	ProTierPriceSats             int64
	FirehoseQueryPriceSats       int64
	WoTExportPriceSats           int64
	LightningProvider            string
	LNBitsURL                    string
	LNBitsInvoiceKey             string
	LNBitsWebhookSecret          string
	NWCURI                       string
	L402SecretKey                string
	L402InvoiceTTL               time.Duration
	ContextVMEnabled             bool
	ContextVMAnnounceRelays      []string
	ContextVMSupportEncryption   bool
}

func Load() *Config {
	_ = godotenv.Load()

	apiKeySet := make(map[string]struct{})
	for _, k := range splitCSV(getEnv("CONDUIT_APP_API_KEYS", "")) {
		apiKeySet[k] = struct{}{}
	}

	blocked := splitCSV(strings.ToLower(getEnv("BLOCKED_KEYWORDS", "")))

	return &Config{
		Port:                         getEnv("RELAY_PORT", "3334"),
		RelayServiceURL:              getEnv("RELAY_SERVICE_URL", "ws://localhost:3334"),
		RelayName:                    getEnv("RELAY_NAME", "Conduit Marketplace Relay"),
		RelayDescription:             getEnv("RELAY_DESCRIPTION", "WoT-verified Nostr Marketplace & Event Markets Relay"),
		RelayPubkey:                  strings.ToLower(getEnv("RELAY_PUBKEY", "")),
		RelayPrivkey:                 strings.ToLower(getEnv("RELAY_PRIVKEY", "")),
		AllowedAppOrigins:            splitCSV(getEnv("ALLOWED_APP_ORIGINS", "*")),
		ConduitAppAPIKeys:            apiKeySet,
		DatabaseURL:                  getEnv("DATABASE_URL", ""),
		DBPoolMode:                   strings.ToLower(getEnv("DB_POOL_MODE", "transaction")),
		DBMaxConns:                   int32(getEnvInt("DB_MAX_CONNS", 25)),
		ConduitRootObserverPubkey:    strings.ToLower(getEnv("CONDUIT_ROOT_OBSERVER_PUBKEY", "")),
		BrainstormSearchRelays:       splitCSV(getEnv("BRAINSTORM_SEARCH_RELAYS", "wss://search.brainstorm.world")),
		BrainstormNIP85Relays:        splitCSV(getEnv("BRAINSTORM_NIP85_RELAYS", "wss://search.brainstorm.world")),
		BrainstormTagRelays:          splitCSV(getEnv("BRAINSTORM_TAG_RELAYS", "wss://search.brainstorm.world")),
		BrainstormTrustedSigners:     splitLowerCSV(getEnv("BRAINSTORM_TRUSTED_SIGNER_PUBKEYS", "")),
		BrainstormSyncInterval:       time.Duration(getEnvInt("BRAINSTORM_SYNC_INTERVAL_SEC", 300)) * time.Second,
		BrainstormCategoryPreloadInt: time.Duration(getEnvInt("BRAINSTORM_CATEGORY_PRELOAD_SEC", 900)) * time.Second,
		BrainstormCacheTTL:           time.Duration(getEnvInt("BRAINSTORM_CACHE_TTL_SEC", 900)) * time.Second,
		BrainstormStaleTTL:           time.Duration(getEnvInt("BRAINSTORM_STALE_TTL_HOURS", 720)) * time.Hour,
		BrainstormTimeout:            time.Duration(getEnvInt("BRAINSTORM_TIMEOUT_MS", 3000)) * time.Millisecond,
		MinPublishWoT:                getEnvFloat("MIN_PUBLISH_WOT_SCORE", 0.05),
		MinDiscoverWoT:               getEnvFloat("MIN_DISCOVER_WOT_SCORE", 0.02),
		NIP42GiftWrapMode:            strings.ToLower(getEnv("NIP42_GIFTWRAP_MODE", "enforce")),
		BlockedKeywords:              blocked,
		FreeTierListingCap:           getEnvInt("FREE_TIER_LISTING_CAP", 10),
		ProTierListingCap:            getEnvInt("PRO_TIER_LISTING_CAP", 250),
		ProTierPriceSats:             int64(getEnvInt("PRO_TIER_PRICE_SATS", 21000)),
		FirehoseQueryPriceSats:       int64(getEnvInt("FIREHOSE_QUERY_PRICE_SATS", 25)),
		WoTExportPriceSats:           int64(getEnvInt("WOT_EXPORT_PRICE_SATS", 10)),
		LightningProvider:            strings.ToLower(getEnv("LIGHTNING_PROVIDER", "lnbits")),
		LNBitsURL:                    getEnv("LNBITS_URL", ""),
		LNBitsInvoiceKey:             getEnv("LNBITS_INVOICE_KEY", ""),
		LNBitsWebhookSecret:          getEnv("LNBITS_WEBHOOK_SECRET", ""),
		NWCURI:                       getEnv("NWC_URI", ""),
		L402SecretKey:                getEnv("L402_SECRET_KEY", ""),
		L402InvoiceTTL:               time.Duration(getEnvInt("L402_INVOICE_TTL_SEC", 900)) * time.Second,
		ContextVMEnabled:             getEnv("CONTEXTVM_ENABLED", "true") == "true",
		ContextVMAnnounceRelays:      splitAnnounceRelays(),
		ContextVMSupportEncryption:   getEnv("CONTEXTVM_SUPPORT_ENCRYPTION", "true") == "true",
	}
}

func splitAnnounceRelays() []string {
	val, exists := os.LookupEnv("CONTEXTVM_ANNOUNCE_RELAYS")
	if !exists {
		return []string{"wss://relay.contextvm.org"}
	}
	trimmed := strings.TrimSpace(val)
	if trimmed == "" || strings.EqualFold(trimmed, "none") {
		return nil
	}
	return splitCSV(trimmed)
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key))); err == nil {
		return v
	}
	return fallback
}

func getEnvFloat(key string, fallback float64) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(key)), 64); err == nil {
		return v
	}
	return fallback
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func splitLowerCSV(s string) []string {
	raw := splitCSV(s)
	for i := range raw {
		raw[i] = strings.ToLower(raw[i])
	}
	return raw
}
