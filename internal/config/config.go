package config

import (
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
	"github.com/joho/godotenv"
)

const (
	DefaultJourneymanListingCap = 21
	DefaultArtisanListingCap    = 210
	DefaultPatronListingCap     = 1200
	DefaultArtisanPriceSats     = 11111
)

type Config struct {
	BindAddress                  string
	Port                         string
	RelayServiceURL              string
	RelayName                    string
	RelayDescription             string
	RelayPubkey                  string
	RelayPrivkey                 string
	AllowedAppOrigins            []string
	ConduitAppAPIKeys            map[string]struct{}
	FeedAppPubkeys               []string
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
	NIP42AuthEnabled             bool
	NIP42AuthMode                string // "giftwrap" | "writes" | "all" | "off"
	NIP98AuthEnabled             bool
	NIP98ProtectAllREST          bool
	NIP98RequireOnUpgrade        bool
	NIP98MaxSkew                 time.Duration
	TrustedProxyCIDRs            []string
	MinGiftWrapPoWBits           int
	MaxEventTags                 int
	HTTPRateLimitPerMin          int
	SearchRateLimitPerMin        int
	PaymentRateLimitPerMin       int
	WSConnRateLimitPerMin        int
	WSEventRateLimitPerMin       int
	ContextVMRateLimitPerMin     int
	MaxPendingChallengesPerActor int
	BlockedKeywords              []string
	JourneymanTierListingCap     int
	ArtisanTierListingCap        int
	ArtisanTierPriceSats         int64
	FirehoseQueryPriceSats       int64
	WoTExportPriceSats           int64
	LightningProvider            string
	LNBitsURL                    string
	LNBitsInvoiceKey             string
	LNBitsWebhookSecret          string
	NWCURI                       string
	L402SecretKey                string
	L402InvoiceTTL               time.Duration
	MonetizationRulesPath        string
	MonetizationLoadFromDB       bool
	ContextVMEnabled             bool
	ContextVMAnnounceRelays      []string
	ContextVMSupportEncryption   bool
}

// RelayHTTPBaseURL derives the HTTP(S) origin (`scheme://host`) for root-mounted relay routes
// (`/docs/`, `/api/v1/*`) from `RELAY_SERVICE_URL`, stripping any WebSocket path suffix.
func RelayHTTPBaseURL(serviceURL string) string {
	u := strings.TrimSuffix(strings.TrimSpace(serviceURL), "/")
	if u == "" {
		return ""
	}
	if parsed, err := url.Parse(u); err == nil && parsed.Host != "" {
		scheme := strings.ToLower(parsed.Scheme)
		switch scheme {
		case "wss":
			scheme = "https"
		case "ws":
			scheme = "http"
		}
		if scheme == "http" || scheme == "https" {
			return scheme + "://" + parsed.Host
		}
	}
	switch {
	case strings.HasPrefix(u, "wss://"):
		return "https://" + strings.TrimPrefix(u, "wss://")
	case strings.HasPrefix(u, "ws://"):
		return "http://" + strings.TrimPrefix(u, "ws://")
	default:
		return u
	}
}

func Load() *Config {
	_ = godotenv.Load()

	apiKeySet := make(map[string]struct{})
	for _, k := range splitCSV(getEnv("CONDUIT_APP_API_KEYS", "")) {
		apiKeySet[k] = struct{}{}
	}

	blocked := splitCSV(strings.ToLower(getEnv("BLOCKED_KEYWORDS", "")))

	nip42Enabled := getEnvBool("NIP42_AUTH_ENABLED", true)
	nip42Mode := strings.ToLower(getEnv("NIP42_AUTH_MODE", ""))
	if nip42Mode == "" {
		// Backwards-compatible fallback to NIP42_GIFTWRAP_MODE if set
		if legacy := strings.ToLower(getEnv("NIP42_GIFTWRAP_MODE", "")); legacy == "off" || legacy == "disable" {
			nip42Enabled = false
			nip42Mode = "off"
		} else {
			nip42Mode = "giftwrap"
		}
	}
	if !nip42Enabled || nip42Mode == "off" {
		nip42Enabled = false
		nip42Mode = "off"
	}

	return &Config{
		BindAddress:                  getEnv("RELAY_BIND_ADDR", "0.0.0.0"),
		Port:                         getEnv("RELAY_PORT", "3334"),
		RelayServiceURL:              getEnv("RELAY_SERVICE_URL", "ws://localhost:3334"),
		RelayName:                    getEnv("RELAY_NAME", "ACE Relay (Agentic Commerce Engine Relay)"),
		RelayDescription:             getEnv("RELAY_DESCRIPTION", "Agentic Commerce Engine Relay — WoT-verified Nostr Marketplace, Event Markets, L402 & ContextVM"),
		RelayPubkey:                  strings.ToLower(getEnv("RELAY_PUBKEY", "")),
		RelayPrivkey:                 strings.ToLower(getEnv("RELAY_PRIVKEY", "")),
		AllowedAppOrigins:            splitCSV(getEnv("ALLOWED_APP_ORIGINS", "*")),
		ConduitAppAPIKeys:            apiKeySet,
		FeedAppPubkeys:               feedAppKeys(getEnv("CONDUIT_FEED_APP_PUBKEYS", "")),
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
		NIP42AuthEnabled:             nip42Enabled,
		NIP42AuthMode:                nip42Mode,
		NIP98AuthEnabled:             getEnvBool("NIP98_AUTH_ENABLED", true),
		NIP98ProtectAllREST:          getEnvBool("NIP98_PROTECT_ALL_REST", false),
		NIP98RequireOnUpgrade:        getEnvBool("NIP98_REQUIRE_ON_UPGRADE", false),
		NIP98MaxSkew:                 time.Duration(getEnvInt("NIP98_MAX_SKEW_SEC", 60)) * time.Second,
		TrustedProxyCIDRs:            splitCSV(getEnv("TRUSTED_PROXY_CIDRS", "")),
		MinGiftWrapPoWBits:           getEnvInt("MIN_GIFTWRAP_POW_BITS", 0),
		MaxEventTags:                 getEnvInt("MAX_EVENT_TAGS", 200),
		HTTPRateLimitPerMin:          getEnvInt("HTTP_RATE_LIMIT_PER_MIN", 120),
		SearchRateLimitPerMin:        getEnvInt("SEARCH_RATE_LIMIT_PER_MIN", 30),
		PaymentRateLimitPerMin:       getEnvInt("PAYMENT_RATE_LIMIT_PER_MIN", 12),
		WSConnRateLimitPerMin:        getEnvInt("WS_CONN_RATE_LIMIT_PER_MIN", 30),
		WSEventRateLimitPerMin:       getEnvInt("WS_EVENT_RATE_LIMIT_PER_MIN", 60),
		ContextVMRateLimitPerMin:     getEnvInt("CONTEXTVM_RATE_LIMIT_PER_MIN", 20),
		MaxPendingChallengesPerActor: getEnvInt("MAX_PENDING_CHALLENGES_PER_ACTOR", 5),
		BlockedKeywords:              blocked,
		JourneymanTierListingCap:     getEnvInt("JOURNEYMAN_TIER_LISTING_CAP", DefaultJourneymanListingCap),
		ArtisanTierListingCap:        getEnvInt("ARTISAN_TIER_LISTING_CAP", DefaultArtisanListingCap),
		ArtisanTierPriceSats:         int64(getEnvInt("ARTISAN_TIER_PRICE_SATS", DefaultArtisanPriceSats)),
		FirehoseQueryPriceSats:       int64(getEnvInt("FIREHOSE_QUERY_PRICE_SATS", 25)),
		WoTExportPriceSats:           int64(getEnvInt("WOT_EXPORT_PRICE_SATS", 10)),
		LightningProvider:            strings.ToLower(getEnv("LIGHTNING_PROVIDER", "lnbits")),
		LNBitsURL:                    getEnv("LNBITS_URL", ""),
		LNBitsInvoiceKey:             getEnv("LNBITS_INVOICE_KEY", ""),
		LNBitsWebhookSecret:          getEnv("LNBITS_WEBHOOK_SECRET", ""),
		NWCURI:                       getEnv("NWC_URI", ""),
		L402SecretKey:                getEnv("L402_SECRET_KEY", ""),
		L402InvoiceTTL:               time.Duration(getEnvInt("L402_INVOICE_TTL_SEC", 900)) * time.Second,
		MonetizationRulesPath:        getEnv("MONETIZATION_RULES_PATH", "config/monetization_rules.json"),
		MonetizationLoadFromDB:       getEnvBool("MONETIZATION_LOAD_FROM_DB", true),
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

func getEnvBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return fallback
	}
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

// IsFeedApp accepts only a key already authenticated by the transport.
func (c *Config) IsFeedApp(verifiedKey string) bool {
	return c != nil && len(verifiedKey) == 64 && slices.Contains(c.FeedAppPubkeys, verifiedKey)
}

func feedAppKeys(raw string) []string {
	var keys []string
	for _, key := range splitCSV(strings.ToLower(raw)) {
		if nostr.IsValid32ByteHex(key) {
			keys = append(keys, key)
			continue
		}
		if strings.HasPrefix(key, "npub1") {
			_, v, err := nip19.Decode(key)
			if pk, ok := v.(nostr.PubKey); err == nil && ok {
				keys = append(keys, pk.Hex())
			}
		}
	}
	return keys
}
