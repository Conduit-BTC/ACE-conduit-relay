package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AccessMode governs how a feed, API endpoint, or ContextVM tool is gated:
//   - "public":             accessible without payment or subscription
//   - "nip98_free":         free, requires authenticated NIP-98 / Nostr pubkey
//   - "subscriber_or_l402": user purchases only. Legacy feed rules load as app_or_l402
//   - "l402_per_call":      always requires per-call L402 / CEP-8 Lightning settlement
//   - "subscriber_only":    restricted strictly to active entitled subscribers
type AccessMode string

const (
	AccessPublic           AccessMode = "public"
	AccessNIP98Free        AccessMode = "nip98_free"
	AccessSubscriberOrL402 AccessMode = "subscriber_or_l402"
	AccessL402PerCall      AccessMode = "l402_per_call"
	AccessSubscriberOnly   AccessMode = "subscriber_only"
)

type TierSpec struct {
	OpenMarketCap            int      `json:"open_market_cap"`
	MerchantsPerMarketCap    int      `json:"merchants_per_market_cap"`
	CommercialHostingAllowed bool     `json:"commercial_hosting_allowed"`
	DisplayName              string   `json:"display_name"`
	PriceSats                int64    `json:"price_sats"`
	DurationDays             int      `json:"duration_days"`
	ActiveListingCap         int      `json:"active_listing_cap"`
	PlacementBoostMultiplier float64  `json:"placement_boost_multiplier"`
	EntitledCapabilities     []string `json:"entitled_capabilities"`
}

type QueryFilterSpec struct {
	Query         string `json:"query,omitempty"`
	Category      string `json:"category,omitempty"`
	ProductFormat string `json:"product_format,omitempty"`
}

type DeliverySpec struct {
	FreeMaxLimit           int      `json:"free_max_limit"`
	PaidMaxLimit           int      `json:"paid_max_limit"`
	MinWoTScore            float64  `json:"min_wot_score"`
	RequireShoppingReady   bool     `json:"require_shopping_ready"`
	RedactFieldsWhenUnpaid []string `json:"redact_fields_when_unpaid,omitempty"`
}

type CapabilityPolicy struct {
	Enabled      bool             `json:"enabled"`
	AccessMode   AccessMode       `json:"access_mode"`
	PriceSats    int64            `json:"price_sats"`
	AllowedTiers []string         `json:"allowed_tiers,omitempty"`
	QueryFilter  *QueryFilterSpec `json:"query_filter,omitempty"`
	Delivery     DeliverySpec     `json:"delivery"`
}

type PromotedSlotsSpec struct {
	Enabled            bool     `json:"enabled"`
	MaxSlots           int      `json:"max_slots"`
	DisclosureLabel    string   `json:"disclosure_label"`
	BoostPriceSats     int64    `json:"boost_price_sats"`
	BoostDurationHours int      `json:"boost_duration_hours"`
	PinnedCoordinates  []string `json:"pinned_coordinates,omitempty"`
}

type PlacementPolicy struct {
	PrioritizeShoppingReady        bool              `json:"prioritize_shopping_ready"`
	WoTWeight                      float64           `json:"wot_weight"`
	ReadinessWeight                float64           `json:"readiness_weight"`
	EnableSubscriberPlacementBoost bool              `json:"enable_subscriber_placement_boost"`
	MinWoTForPlacement             float64           `json:"min_wot_for_placement"`
	PromotedSlots                  PromotedSlotsSpec `json:"promoted_slots"`
}

type MonetizationRuleset struct {
	RulesetID    string                      `json:"ruleset_id"`
	Version      int                         `json:"version"`
	Description  string                      `json:"description,omitempty"`
	Tiers        map[string]TierSpec         `json:"tiers"`
	Capabilities map[string]CapabilityPolicy `json:"capabilities"`
	Placement    PlacementPolicy             `json:"placement"`
}

type Engine struct {
	mu      sync.RWMutex
	cfg     *config.Config
	current MonetizationRuleset
	source  string // "default", "json_file", "supabase_db"
}

func NewEngine(cfg *config.Config) *Engine {
	e := &Engine{
		cfg:     cfg,
		current: DefaultRuleset(cfg),
		source:  "default",
	}
	if cfg != nil && strings.TrimSpace(cfg.MonetizationRulesPath) != "" {
		if err := e.LoadFromFile(cfg.MonetizationRulesPath); err == nil {
			e.source = "json_file"
		}
	}
	return e
}

func DefaultRuleset(cfg *config.Config) MonetizationRuleset {
	freeCap := config.DefaultJourneymanListingCap
	artisanCap := config.DefaultArtisanListingCap
	artisanPrice := int64(config.DefaultArtisanPriceSats)
	firehosePrice := int64(25)
	wotPrice := int64(10)
	minWoT := 0.02

	if cfg != nil {
		if cfg.JourneymanTierListingCap > 0 {
			freeCap = cfg.JourneymanTierListingCap
		}
		if cfg.ArtisanTierListingCap > 0 {
			artisanCap = cfg.ArtisanTierListingCap
		}
		if cfg.ArtisanTierPriceSats > 0 {
			artisanPrice = cfg.ArtisanTierPriceSats
		}
		if cfg.FirehoseQueryPriceSats > 0 {
			firehosePrice = cfg.FirehoseQueryPriceSats
		}
		if cfg.WoTExportPriceSats > 0 {
			wotPrice = cfg.WoTExportPriceSats
		}
		if cfg.MinDiscoverWoT >= 0 {
			minWoT = cfg.MinDiscoverWoT
		}
	}

	rs := MonetizationRuleset{
		RulesetID:   "ace-default-v1",
		Version:     1,
		Description: "Default ACE Relay monetization, subscriber entitlement, and placement ruleset",
		Tiers: map[string]TierSpec{
			"journeyman": {
				DisplayName:              "Journeyman",
				PriceSats:                0,
				DurationDays:             0,
				ActiveListingCap:         freeCap,
				PlacementBoostMultiplier: 1.0,
				EntitledCapabilities:     []string{},
			},
			"craftsman": {
				DisplayName:              "Craftsman",
				PriceSats:                4200,
				DurationDays:             30,
				ActiveListingCap:         69,
				PlacementBoostMultiplier: 1.0,
				EntitledCapabilities:     []string{"wot:personal"},
			},
			"artisan": {
				OpenMarketCap:            1,
				MerchantsPerMarketCap:    25,
				DisplayName:              "Artisan",
				PriceSats:                artisanPrice,
				DurationDays:             30,
				ActiveListingCap:         artisanCap,
				PlacementBoostMultiplier: 1.15,
				EntitledCapabilities:     []string{"wot:personal"},
			},
			"guildmaster": {
				OpenMarketCap:            2,
				MerchantsPerMarketCap:    100,
				CommercialHostingAllowed: true,
				DisplayName:              "Guildmaster",
				PriceSats:                21000,
				DurationDays:             30,
				ActiveListingCap:         690,
				PlacementBoostMultiplier: 1.0,
				EntitledCapabilities:     []string{"wot:personal"},
			},
			"patron": {
				OpenMarketCap:            3,
				MerchantsPerMarketCap:    250,
				CommercialHostingAllowed: true,
				DisplayName:              "Patron",
				PriceSats:                42000,
				DurationDays:             30,
				ActiveListingCap:         config.DefaultPatronListingCap,
				PlacementBoostMultiplier: 1.25,
				EntitledCapabilities:     []string{"wot:personal"},
			},
		},
		Capabilities: map[string]CapabilityPolicy{
			"event:host": {
				Enabled: true, AccessMode: AccessSubscriberOnly,
				AllowedTiers: []string{"artisan", "guildmaster", "patron"},
			},
			"feed:favorites": {
				Enabled:    true,
				AccessMode: AccessPublic,
				PriceSats:  0,
				Delivery:   DeliverySpec{FreeMaxLimit: 48, PaidMaxLimit: 100, MinWoTScore: minWoT},
			},
			"feed:search": {
				Enabled:    true,
				AccessMode: AccessPublic,
				PriceSats:  0,
				Delivery:   DeliverySpec{FreeMaxLimit: 100, PaidMaxLimit: 250, MinWoTScore: minWoT},
			},
			"feed:firehose": {
				Enabled:    true,
				AccessMode: AccessAppOrL402,
				PriceSats:  firehosePrice,
				Delivery:   DeliverySpec{FreeMaxLimit: 0, PaidMaxLimit: 250, MinWoTScore: minWoT},
			},
			"wot:export": {
				Enabled:    true,
				AccessMode: AccessAppOrL402,
				PriceSats:  wotPrice,
				Delivery:   DeliverySpec{FreeMaxLimit: 0, PaidMaxLimit: 500, MinWoTScore: minWoT},
			},
			"placement:boost": {
				Enabled:      false,
				AccessMode:   AccessL402PerCall,
				PriceSats:    1000,
				AllowedTiers: []string{"artisan", "patron"},
			},
		},
		Placement: PlacementPolicy{
			PrioritizeShoppingReady:        true,
			WoTWeight:                      0.60,
			ReadinessWeight:                0.40,
			EnableSubscriberPlacementBoost: false,
			MinWoTForPlacement:             0.10,
			PromotedSlots: PromotedSlotsSpec{
				Enabled:            false,
				MaxSlots:           2,
				DisclosureLabel:    "promoted",
				BoostPriceSats:     1000,
				BoostDurationHours: 24,
			},
		},
	}
	for id, tier := range rs.Tiers {
		if tier.PriceSats > 0 {
			rs.Capabilities["subscription:"+id] = CapabilityPolicy{
				Enabled: true, AccessMode: AccessL402PerCall, PriceSats: tier.PriceSats,
			}
		}
	}
	return rs
}

func (e *Engine) LoadFromFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return e.LoadFromJSON(raw, "json_file")
}

func (e *Engine) LoadFromJSON(raw []byte, source string) error {
	// An account catalog is a provisioning input. Loading it as a ruleset
	// would silently clear ACE's tiers and capability policies.
	var input struct {
		MonetizationRuleset
		Offers         json.RawMessage `json:"offers"`
		AccountCatalog json.RawMessage `json:"account_catalog"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return fmt.Errorf("parse monetization rules json: %w", err)
	}
	if input.Offers != nil || input.AccountCatalog != nil {
		return fmt.Errorf("managed account catalog cannot be used as an ACE ruleset")
	}
	parsed := input.MonetizationRuleset
	if parsed.RulesetID == "" {
		parsed.RulesetID = "custom-ruleset"
	}
	if parsed.Tiers == nil {
		parsed.Tiers = map[string]TierSpec{}
	}
	if parsed.Capabilities == nil {
		parsed.Capabilities = map[string]CapabilityPolicy{}
	}
	separateApplicationAccess(&parsed)
	if parsed.Placement.PromotedSlots.DisclosureLabel == "" {
		parsed.Placement.PromotedSlots.DisclosureLabel = "promoted"
	}
	e.mu.Lock()
	e.current = parsed
	if source != "" {
		e.source = source
	}
	e.mu.Unlock()
	return nil
}

// SyncFromSupabase overlays an active ruleset from `public.monetization_rulesets` when `is_active = TRUE`.
func (e *Engine) SyncFromSupabase(ctx context.Context, db *pgxpool.Pool) error {
	if db == nil || (e.cfg != nil && !e.cfg.MonetizationLoadFromDB) {
		return nil
	}
	var rawJSON []byte
	err := db.QueryRow(ctx, `
		SELECT rules_json
		FROM public.monetization_rulesets
		WHERE is_active = TRUE
		ORDER BY updated_at DESC LIMIT 1`).Scan(&rawJSON)
	if err != nil || len(rawJSON) == 0 || string(rawJSON) == "{}" {
		return nil
	}
	return e.LoadFromJSON(rawJSON, "supabase_db")
}

func (e *Engine) Snapshot() (MonetizationRuleset, string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return cloneRuleset(e.current), e.source
}

func cloneRuleset(in MonetizationRuleset) MonetizationRuleset {
	out := in
	if in.Tiers != nil {
		out.Tiers = make(map[string]TierSpec, len(in.Tiers))
		for k, v := range in.Tiers {
			v.EntitledCapabilities = slices.Clone(v.EntitledCapabilities)
			out.Tiers[k] = v
		}
	}
	if in.Capabilities != nil {
		out.Capabilities = make(map[string]CapabilityPolicy, len(in.Capabilities))
		for k, v := range in.Capabilities {
			v.AllowedTiers = slices.Clone(v.AllowedTiers)
			v.Delivery.RedactFieldsWhenUnpaid = slices.Clone(v.Delivery.RedactFieldsWhenUnpaid)
			if v.QueryFilter != nil {
				qf := *v.QueryFilter
				v.QueryFilter = &qf
			}
			out.Capabilities[k] = v
		}
	}
	out.Placement.PromotedSlots.PinnedCoordinates = slices.Clone(in.Placement.PromotedSlots.PinnedCoordinates)
	return out
}

func (e *Engine) Capability(key string) (CapabilityPolicy, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	c, ok := e.current.Capabilities[key]
	return c, ok
}

func (e *Engine) Tier(name string) (TierSpec, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	t, ok := e.current.Tiers[strings.ToLower(strings.TrimSpace(name))]
	return t, ok
}

func (e *Engine) Placement() PlacementPolicy {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.current.Placement
}

// IsSubscriberEntitled checks whether `pubkey` holds an active unexpired subscription in
// `public.subscriber_entitlements` (or `public.profiles`) granting access to `capabilityKey`.
func (e *Engine) IsSubscriberEntitled(ctx context.Context, db *pgxpool.Pool, pubkey string, capabilityKey string) (bool, string) {
	if IsApplicationCapability(capabilityKey) {
		return false, ""
	}
	pubkey = strings.ToLower(strings.TrimSpace(pubkey))
	if db == nil || !nostr.IsValid32ByteHex(pubkey) {
		return false, ""
	}
	capPol, hasCap := e.Capability(capabilityKey)

	// 1. Check explicit `public.subscriber_entitlements` ledger first (enforcing profile moderation status)
	rows, err := db.Query(ctx, `
		SELECT se.tier, se.entitled_capabilities
		FROM public.subscriber_entitlements se
		JOIN public.profiles p ON p.pubkey = se.pubkey
		WHERE se.pubkey = $1
		  AND p.policy_status = 'allowed'
		  AND se.status = 'active'
		  AND se.starts_at <= NOW()
		  AND se.expires_at > NOW()
		ORDER BY se.expires_at DESC`, pubkey)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var tier string
			var caps []string
			if rows.Scan(&tier, &caps) == nil {
				if e.tierOrCapsGrant(tier, caps, capabilityKey, capPol, hasCap) {
					return true, tier
				}
			}
		}
	}

	// 2. Fallback check against `public.profiles` active subscription state
	var profTier string
	var profExp *time.Time
	if err := db.QueryRow(ctx, `
		SELECT subscription_tier, subscription_expires_at
		FROM public.profiles
		WHERE pubkey = $1 AND policy_status = 'allowed'`, pubkey).Scan(&profTier, &profExp); err == nil {
		if profTier != "" && profTier != "journeyman" && (profExp == nil || time.Now().Before(*profExp)) {
			if e.tierOrCapsGrant(profTier, nil, capabilityKey, capPol, hasCap) {
				return true, profTier
			}
		}
	}

	return false, ""
}

func (e *Engine) tierOrCapsGrant(tier string, rowCaps []string, capabilityKey string, capPol CapabilityPolicy, hasCap bool) bool {
	if IsApplicationCapability(capabilityKey) {
		return false
	}
	if slices.Contains(rowCaps, "*") || slices.Contains(rowCaps, capabilityKey) {
		return true
	}
	if hasCap && len(capPol.AllowedTiers) > 0 && slices.Contains(capPol.AllowedTiers, tier) {
		return true
	}
	if tierSpec, ok := e.Tier(tier); ok {
		if slices.Contains(tierSpec.EntitledCapabilities, "*") || slices.Contains(tierSpec.EntitledCapabilities, capabilityKey) {
			return true
		}
	}
	return false
}

// GrantSubscriptionEntitlement records direct relay purchases only.
// Account Management writes explicit grants to the ledger independently.
func (e *Engine) GrantSubscriptionEntitlement(
	ctx context.Context,
	db *pgxpool.Pool,
	pubkey string,
	tierName string,
	source string,
	paymentHash string,
) (TierSpec, error) {
	if source != "l402" && source != "contextvm_cep8" {
		return TierSpec{}, fmt.Errorf("direct relay purchase requires L402 or ContextVM settlement")
	}
	tierSpec, ok := e.Tier(tierName)
	if !ok || tierSpec.PriceSats <= 0 {
		return TierSpec{}, fmt.Errorf("unknown or non-purchasable tier %q", tierName)
	}
	if tierSpec.DurationDays <= 0 {
		tierSpec.DurationDays = 30
	}
	if tierSpec.PlacementBoostMultiplier < 1.0 {
		tierSpec.PlacementBoostMultiplier = 1.0
	}

	if db == nil {
		return tierSpec, nil
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return tierSpec, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	freeCap := config.DefaultJourneymanListingCap
	if e.cfg != nil && e.cfg.JourneymanTierListingCap > 0 {
		freeCap = e.cfg.JourneymanTierListingCap
	}

	// Ensure profile row exists and promote buyer -> merchant (preserving admin).
	// `subscription_tier`, `active_listing_cap`, and `subscription_expires_at` are synchronized
	// authoritatively by `trg_sync_profile_entitlement` upon inserting into `subscriber_entitlements`.
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.profiles (pubkey, role, active_listing_cap)
		VALUES ($1, 'merchant', $2)
		ON CONFLICT (pubkey) DO UPDATE SET
			role = CASE WHEN public.profiles.role = 'admin' THEN 'admin' ELSE 'merchant' END`,
		pubkey, freeCap); err != nil {
		return tierSpec, err
	}

	var payHashPtr *string
	if strings.TrimSpace(paymentHash) != "" {
		h := strings.ToLower(strings.TrimSpace(paymentHash))
		payHashPtr = &h

		var alreadyGranted bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM public.subscriber_entitlements WHERE payment_hash = $1
			)`, h).Scan(&alreadyGranted); err == nil && alreadyGranted {
			return tierSpec, tx.Commit(ctx)
		}
	}
	caps := tierSpec.EntitledCapabilities
	if caps == nil {
		caps = []string{}
	}

	// Preserve early renewals across both relay payment rails. An external
	// grant has its own term and must never extend a direct purchase.
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.subscriber_entitlements (
			pubkey, tier, status, active_listing_cap, entitled_capabilities,
			placement_boost, payment_hash, source, starts_at, expires_at
		) VALUES (
			$1, $2, 'active', $3, $4,
			$5, $6, $7, NOW(),
			GREATEST(
				COALESCE((
					SELECT MAX(se.expires_at)
					FROM public.subscriber_entitlements se
					WHERE se.pubkey = $1
					  AND se.tier = $2
					  AND se.source IN ('l402', 'contextvm_cep8')
					  AND se.status = 'active'
					  AND se.expires_at > NOW()
				), NOW()),
				NOW()
			) + ($8 || ' days')::interval
		)`,
		pubkey, tierName, tierSpec.ActiveListingCap, caps,
		tierSpec.PlacementBoostMultiplier, payHashPtr, source, fmt.Sprintf("%d", tierSpec.DurationDays)); err != nil {
		return tierSpec, err
	}

	return tierSpec, tx.Commit(ctx)
}

// ApplyDeliveryRules filters, caps, and optionally redacts fields from feed items based on the active JSON ruleset.
func (e *Engine) ApplyDeliveryRules(cards []map[string]any, isPaidOrEntitled bool, pol CapabilityPolicy) []map[string]any {
	hasExplicitLimits := pol.Delivery.FreeMaxLimit > 0 || pol.Delivery.PaidMaxLimit > 0
	var maxItems int
	if isPaidOrEntitled {
		maxItems = pol.Delivery.PaidMaxLimit
		if maxItems <= 0 {
			maxItems = pol.Delivery.FreeMaxLimit
		}
	} else {
		maxItems = pol.Delivery.FreeMaxLimit
	}
	if hasExplicitLimits && maxItems <= 0 {
		return []map[string]any{}
	}

	out := make([]map[string]any, 0, len(cards))
	for _, c := range cards {
		if pol.Delivery.RequireShoppingReady {
			ready, ok := c["unilateral_checkout"].(bool)
			if !ok {
				ready, ok = c["merchant_shopping_ready"].(bool)
			}
			if !ok || !ready {
				continue
			}
		}
		if pol.Delivery.MinWoTScore > 0 {
			if wot, ok := c["merchant_wot_score"].(float64); ok && wot < pol.Delivery.MinWoTScore {
				continue
			}
			if wot, ok := c["wot_score"].(float64); ok && wot < pol.Delivery.MinWoTScore {
				continue
			}
		}

		cloned := make(map[string]any, len(c)+2)
		for k, v := range c {
			cloned[k] = v
		}
		if _, hasPlacement := cloned["placement"]; !hasPlacement {
			cloned["placement"] = "organic"
		}

		if !isPaidOrEntitled && len(pol.Delivery.RedactFieldsWhenUnpaid) > 0 {
			for _, field := range pol.Delivery.RedactFieldsWhenUnpaid {
				delete(cloned, field)
			}
			cloned["redacted_fields"] = pol.Delivery.RedactFieldsWhenUnpaid
		}

		out = append(out, cloned)
		if maxItems > 0 && len(out) >= maxItems {
			break
		}
	}
	return out
}

// ApplyProductPlacement prepends/annotates eligible promoted slots when `placement.promoted_slots.enabled = true`,
// strictly enforcing `min_wot_for_placement` so low-trust/spam items can never buy placement.
func (e *Engine) ApplyProductPlacement(
	ctx context.Context,
	db *pgxpool.Pool,
	feedScope string,
	organicCards []map[string]any,
	country string,
) []map[string]any {
	return e.ApplyProductPlacementWithFilters(ctx, db, feedScope, organicCards, country, "", "")
}

// ApplyProductPlacementWithFilters additionally constrains promoted slots to match any active
// category or `product_format` (`digital` | `physical`) filter on scoped/custom feeds.
func (e *Engine) ApplyProductPlacementWithFilters(
	ctx context.Context,
	dbPool *pgxpool.Pool,
	feedScope string,
	organicCards []map[string]any,
	country string,
	category string,
	productFormat string,
) []map[string]any {
	pl := e.Placement()
	for _, c := range organicCards {
		if _, ok := c["placement"]; !ok {
			c["placement"] = "organic"
		}
	}
	if !pl.PromotedSlots.Enabled || pl.PromotedSlots.MaxSlots <= 0 || dbPool == nil {
		return organicCards
	}

	label := pl.PromotedSlots.DisclosureLabel
	if label == "" {
		label = "promoted"
	}

	catLower := strings.ToLower(strings.TrimSpace(category))
	fmtLower := strings.ToLower(strings.TrimSpace(productFormat))
	if fmtLower != "digital" && fmtLower != "physical" {
		fmtLower = ""
	}

	// Collect promoted coordinates from both JSON `pinned_coordinates` and active `public.paid_placements`
	// (applying listing/merchant/country/category/format eligibility BEFORE paid_placements LIMIT so
	// out-of-filter placements cannot crowd out eligible promoted slots).
	var targetCoords []string
	for _, pc := range pl.PromotedSlots.PinnedCoordinates {
		if strings.TrimSpace(pc) != "" {
			targetCoords = append(targetCoords, strings.TrimSpace(pc))
		}
	}

	rows, err := dbPool.Query(ctx, `
		SELECT pp.target_coordinate
		FROM public.paid_placements pp
		JOIN public.marketplace_listings ml ON ml.coordinate = pp.target_coordinate
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE pp.status = 'active'
		  AND pp.starts_at <= NOW()
		  AND pp.expires_at > NOW()
		  AND pp.target_coordinate IS NOT NULL
		  AND (pp.feed_scope = 'all' OR pp.feed_scope = $1)
		  AND `+db.EligibleListingWhereSQL("$2", "$3")+`
		  AND ($4 = '' OR $4 = ANY(ml.categories))
		  AND ($5 = '' OR ml.product_format = $5)
		ORDER BY pp.priority_order ASC, pp.boost_multiplier DESC
		LIMIT $6`, feedScope, pl.MinWoTForPlacement, country, catLower, fmtLower, pl.PromotedSlots.MaxSlots*2)
	if err == nil {
		for rows.Next() {
			var tc string
			if rows.Scan(&tc) == nil && tc != "" && !slices.Contains(targetCoords, tc) {
				targetCoords = append(targetCoords, tc)
			}
		}
		rows.Close()
	}
	if len(targetCoords) == 0 {
		return organicCards
	}

	// Hydrate only promoted items whose merchant satisfies `min_wot_for_placement`, `policy_status = 'allowed'`,
	// and any active shopper country / category / product_format constraints.
	pRows, pErr := dbPool.Query(ctx, `
		SELECT ml.coordinate, ml.event_id, ml.pubkey, ml.d_tag, ml.title, ml.summary,
		       ml.price_amount, ml.price_currency, ml.image_urls,
		       ml.product_shopping_ready, p.merchant_shopping_ready,
		       COALESCE(p.display_name, p.name, ''), p.wot_score
		FROM public.marketplace_listings ml
		JOIN public.profiles p ON p.pubkey = ml.pubkey
		WHERE ml.coordinate = ANY($1::text[])
		  AND `+db.EligibleListingWhereSQL("$2", "$3")+`
		  AND ($5 = '' OR $5 = ANY(ml.categories))
		  AND ($6 = '' OR ml.product_format = $6)
		ORDER BY array_position($1::text[], ml.coordinate) ASC
		LIMIT $4`, targetCoords, pl.MinWoTForPlacement, country, pl.PromotedSlots.MaxSlots, catLower, fmtLower)
	if pErr != nil {
		return organicCards
	}
	defer pRows.Close()

	var promoted []map[string]any
	promotedCoords := make(map[string]bool)
	for pRows.Next() {
		var coord, evID, pk, dTag, title, curr, mName string
		var summary *string
		var price, wot float64
		var imgs []string
		var prodReady, merchReady bool
		if pRows.Scan(&coord, &evID, &pk, &dTag, &title, &summary, &price, &curr, &imgs, &prodReady, &merchReady, &mName, &wot) == nil {
			promotedCoords[coord] = true
			promoted = append(promoted, map[string]any{
				"coordinate":              coord,
				"event_id":                evID,
				"pubkey":                  pk,
				"d_tag":                   dTag,
				"title":                   title,
				"summary":                 summary,
				"price_amount":            price,
				"price_currency":          curr,
				"image_urls":              imgs,
				"product_shopping_ready":  prodReady,
				"merchant_shopping_ready": merchReady,
				"unilateral_checkout":     prodReady && merchReady,
				"merchant_name":           mName,
				"merchant_wot_score":      wot,
				"placement":               label,
			})
		}
	}
	if len(promoted) == 0 {
		return organicCards
	}

	merged := make([]map[string]any, 0, len(promoted)+len(organicCards))
	merged = append(merged, promoted...)
	for _, c := range organicCards {
		coord, _ := c["coordinate"].(string)
		if !promotedCoords[coord] {
			merged = append(merged, c)
		}
	}
	return merged
}
