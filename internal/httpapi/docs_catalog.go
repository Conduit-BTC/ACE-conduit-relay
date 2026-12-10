package httpapi

import (
	"strings"
	"unicode"
)

type docsParam struct {
	Name        string
	In          string
	Type        string
	Required    bool
	Description string
	Enum        []string
}

type docsResponse struct {
	Status      string
	Description string
}

type docsEndpoint struct {
	Method      string
	Path        string
	Summary     string
	Description string
	Auth        string
	Access      string
	Params      []docsParam
	RequestBody string
	Responses   []docsResponse
	Example     string
	SamplePath  string
	Security    []string
}

type docsGroup struct {
	ID          string
	Title       string
	Description string
	Endpoints   []docsEndpoint
}

func docsCatalog() []docsGroup {
	return []docsGroup{
		{
			ID:          "discovery",
			Title:       "Health, discovery, and rulesets",
			Description: "Unauthenticated operational metadata, payment capabilities, and the active monetization ruleset.",
			Endpoints: []docsEndpoint{
				{
					Method:      "GET",
					Path:        "/api/v1/health",
					Summary:     "Service health snapshot",
					Description: "Returns Supabase connectivity, the configured Lightning provider, NIP-42/NIP-98 state, ContextVM enablement, and Brainstorm relay circuit-breaker health.",
					Auth:        "Public",
					Access:      "Unauthenticated",
					Responses: []docsResponse{
						{Status: "200", Description: "JSON health snapshot"},
					},
					Example:    "curl \"$ACE_API/health\"",
					SamplePath: "/api/v1/health",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/payments/discovery",
					Summary:     "Payment and ContextVM discovery",
					Description: "Returns L402 prices, protected payment routes, active ruleset identity, subscriber tiers, placement settings, ContextVM transport metadata, and MCP tool schemas.",
					Auth:        "Public",
					Access:      "Unauthenticated",
					Responses: []docsResponse{
						{Status: "200", Description: "Payment, ruleset, and ContextVM discovery document"},
					},
					Example:    "curl \"$ACE_API/payments/discovery\"",
					SamplePath: "/api/v1/payments/discovery",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/payments/ruleset",
					Summary:     "Active monetization ruleset",
					Description: "Returns the active JSON ruleset governing access modes, subscriber entitlements, free/paid delivery limits, field redaction, search filters, and promoted placement policy.",
					Auth:        "Public",
					Access:      "Unauthenticated",
					Responses: []docsResponse{
						{Status: "200", Description: "Ruleset source and complete ruleset JSON"},
					},
					Example:    "curl \"$ACE_API/payments/ruleset\"",
					SamplePath: "/api/v1/payments/ruleset",
				},
			},
		},
		{
			ID:          "feeds",
			Title:       "Marketplace feeds",
			Description: "Display snapshots for buyer applications. Feed responses are marked non-reservable; clients must perform a live WebSocket authority check before checkout.",
			Endpoints: []docsEndpoint{
				{
					Method:      "GET",
					Path:        "/api/v1/feeds/favorites",
					Summary:     "Weighted featured feed",
					Description: "Returns weighted-random products, merchants, and events. Higher Web-of-Trust and checkout-readiness scores increase selection weight. /api/v1/feeds/featured is an alias.",
					Auth:        "Public or NIP-98, depending on ruleset",
					Access:      "Ruleset capability feed:favorites",
					Params: []docsParam{
						{Name: "country", In: "query", Type: "string", Description: "ISO shopper country override"},
						{Name: "region", In: "query", Type: "string", Description: "Shopper region or subdivision"},
						{Name: "min_wot", In: "query", Type: "number", Description: "Minimum merchant/listing WoT score"},
						{Name: "limit", In: "query", Type: "integer", Description: "Items per group; default 12, maximum 48"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "products, merchants, events, access grant, and shopper location"},
						{Status: "401", Description: "NIP-98 required by the active access mode"},
						{Status: "402", Description: "L402 payment required by the active access mode"},
					},
					Example:    "curl \"$ACE_API/feeds/favorites?limit=12\"",
					SamplePath: "/api/v1/feeds/favorites",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/feeds/search",
					Summary:     "Unified marketplace search",
					Description: "Searches products, merchants, events, or verified event-catalog items through the four-tier cache/Brainstorm/stale-cache/PostgreSQL resilience pipeline.",
					Auth:        "Public or NIP-98, depending on ruleset",
					Access:      "Ruleset capability feed:search",
					Params: []docsParam{
						{Name: "q", In: "query", Type: "string", Description: "Search keywords"},
						{Name: "scope", In: "query", Type: "string", Description: "Result scope", Enum: []string{"all", "products", "merchants", "events", "event_catalog"}},
						{Name: "category", In: "query", Type: "string", Description: "Product category/tag filter"},
						{Name: "merchant_pubkey", In: "query", Type: "string", Description: "Restrict to one merchant catalog"},
						{Name: "market", In: "query", Type: "string", Description: "Market coordinate or d-tag required for event_catalog"},
						{Name: "occurrence", In: "query", Type: "string", Description: "Occurrence coordinate or d-tag required for event_catalog"},
						{Name: "country", In: "query", Type: "string", Description: "ISO shopper country override"},
						{Name: "region", In: "query", Type: "string", Description: "Shopper region or subdivision"},
						{Name: "observer", In: "query", Type: "string", Description: "Optional 64-hex WoT observer override, or me with NIP-98"},
						{Name: "min_wot", In: "query", Type: "number", Description: "Minimum WoT score"},
						{Name: "include_ended", In: "query", Type: "boolean", Description: "Include ended event markets when scope=events"},
						{Name: "limit", In: "query", Type: "integer", Description: "Default 24, maximum 100"},
						{Name: "offset", In: "query", Type: "integer", Description: "Pagination offset"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Grouped search results with source such as cache_fresh, brainstorm_live, cache_stale_fallback, or postgres_local_fallback"},
						{Status: "400", Description: "Invalid or incomplete scope-specific parameters"},
						{Status: "401", Description: "NIP-98 required by the active access mode"},
						{Status: "402", Description: "L402 payment required by the active access mode"},
					},
					Example:    "curl \"$ACE_API/feeds/search?scope=all&q=coffee\"",
					SamplePath: "/api/v1/feeds/search?scope=all&q=coffee",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/feeds/categories",
					Summary:     "List category feeds",
					Description: "Lists active predefined Brainstorm category searches, their cache cardinality, and last preload time.",
					Auth:        "Public",
					Access:      "Unauthenticated",
					Responses: []docsResponse{
						{Status: "200", Description: "Array of active category-feed descriptors"},
					},
					Example:    "curl \"$ACE_API/feeds/categories\"",
					SamplePath: "/api/v1/feeds/categories",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/feeds/categories/{slug}",
					Summary:     "Category product feed",
					Description: "Serves a preloaded category feed or executes a narrowed Brainstorm search when the cache is empty or q is supplied.",
					Auth:        "Public",
					Access:      "Rate-limited public read",
					Params: []docsParam{
						{Name: "slug", In: "path", Type: "string", Required: true, Description: "Category slug"},
						{Name: "q", In: "query", Type: "string", Description: "Optional sub-search within the category"},
						{Name: "country", In: "query", Type: "string", Description: "ISO shopper country override"},
						{Name: "min_wot", In: "query", Type: "number", Description: "Minimum WoT score"},
						{Name: "limit", In: "query", Type: "integer", Description: "Default 24, maximum 100"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Hydrated product display snapshots"},
						{Status: "404", Description: "Category not found or inactive"},
					},
					Example: "curl \"$ACE_API/feeds/categories/<slug>?q=espresso\"",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/feeds/events",
					Summary:     "Event-market discovery",
					Description: "Returns active event markets first, upcoming markets next, and ended markets only when requested.",
					Auth:        "Public",
					Access:      "Unauthenticated",
					Params: []docsParam{
						{Name: "q", In: "query", Type: "string", Description: "Optional event-market text filter"},
						{Name: "include_ended", In: "query", Type: "boolean", Description: "Include ended markets when true"},
						{Name: "limit", In: "query", Type: "integer", Description: "Default 20, maximum 100"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Event-market display snapshots"},
					},
					Example:    "curl \"$ACE_API/feeds/events?limit=20\"",
					SamplePath: "/api/v1/feeds/events",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/feeds/events/{marketRef}/catalog",
					Summary:     "Verified event catalog",
					Description: "Returns organizer-admitted, active-occurrence, terms_hash-verified booth SKUs with effective prices, quantities, handoff metadata, and booth event IDs for checkout pinning.",
					Auth:        "Public",
					Access:      "Unauthenticated",
					Params: []docsParam{
						{Name: "marketRef", In: "path", Type: "string", Required: true, Description: "Full 30409 coordinate or market d-tag"},
						{Name: "occurrence", In: "query", Type: "string", Description: "Occurrence coordinate or d-tag"},
						{Name: "merchant_pubkey", In: "query", Type: "string", Description: "Filter to one merchant booth"},
						{Name: "q", In: "query", Type: "string", Description: "Optional text filter"},
						{Name: "limit", In: "query", Type: "integer", Description: "Default 30, maximum 100"},
						{Name: "offset", In: "query", Type: "integer", Description: "Pagination offset"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Verified booth SKU display snapshots"},
					},
					Example: "curl \"$ACE_API/feeds/events/<market-ref>/catalog?occurrence=<occurrence-ref>\"",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/feeds/following",
					Summary:     "Listings from followed merchants",
					Description: "Returns chronological active listings from merchants followed by a shopper pubkey. pubkey=me requires NIP-98 authentication.",
					Auth:        "Public with pubkey; NIP-98 for pubkey=me",
					Access:      "Unauthenticated when an explicit valid pubkey is supplied",
					Params: []docsParam{
						{Name: "pubkey", In: "query", Type: "string", Required: true, Description: "64-hex shopper pubkey, or me with NIP-98"},
						{Name: "limit", In: "query", Type: "integer", Description: "Default 24, maximum 100"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Active followed-merchant listings"},
						{Status: "400", Description: "Missing or invalid pubkey"},
					},
					Example: "curl \"$ACE_API/feeds/following?pubkey=<64-hex-pubkey>\"",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/feeds/custom/{feedKey}",
					Summary:     "Ruleset-defined custom feed",
					Description: "Dynamically serves a feed:custom:<feedKey> capability from the active monetization ruleset, including its configured access mode, limits, WoT floor, query filter, and unpaid redaction rules.",
					Auth:        "Depends on ruleset access mode",
					Access:      "Ruleset capability feed:custom:<feedKey>",
					Params: []docsParam{
						{Name: "feedKey", In: "path", Type: "string", Required: true, Description: "Custom feed key"},
						{Name: "q", In: "query", Type: "string", Description: "Optional query override"},
						{Name: "category", In: "query", Type: "string", Description: "Optional category override"},
						{Name: "country", In: "query", Type: "string", Description: "ISO shopper country override"},
						{Name: "limit", In: "query", Type: "integer", Description: "Bounded by the active ruleset"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Custom feed results"},
						{Status: "401", Description: "NIP-98 required"},
						{Status: "402", Description: "L402 payment required"},
						{Status: "403", Description: "Subscriber-only access or disabled capability"},
						{Status: "404", Description: "Custom feed not defined or disabled"},
					},
					Example: "curl \"$ACE_API/feeds/custom/<feed-key>\"",
				},
			},
		},
		{
			ID:          "merchants",
			Title:       "Merchants, labels, and telemetry",
			Description: "Merchant profile hydration, signed NIP-32 labels, and merchant-private operational telemetry.",
			Endpoints: []docsEndpoint{
				{
					Method:      "GET",
					Path:        "/api/v1/merchants/{pubkey}",
					Summary:     "Enriched merchant profile",
					Description: "Returns profile, payment, WoT, policy, hours, tag, shipping, event, and linked-social sections. The fields query parameter selects a sparse fieldset for checkout-sized responses.",
					Auth:        "Public or NIP-98 if all REST reads are protected",
					Access:      "Rate-limited public read",
					Params: []docsParam{
						{Name: "pubkey", In: "path", Type: "string", Required: true, Description: "64-hex merchant pubkey"},
						{Name: "fields", In: "query", Type: "string", Description: "Comma-separated sparse fieldset: profile,payment,wot,policies,hours,tags,shipping,events,social"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Merchant profile sections"},
						{Status: "400", Description: "Invalid pubkey"},
						{Status: "404", Description: "Merchant profile not indexed"},
					},
					Example: "curl \"$ACE_API/merchants/<merchant-pubkey>?fields=shipping,payment\"",
				},
				{
					Method:      "POST",
					Path:        "/api/v1/merchants/{pubkey}/tags",
					Summary:     "Publish merchant label",
					Description: "Accepts a signed Nostr kind:1985 NIP-32 label event, verifies its Schnorr signature and subject pubkey, stores the tag locally, and publishes upstream to configured Brainstorm tag relays.",
					Auth:        "Signed kind:1985 event body",
					Access:      "Payment rate limited",
					Params: []docsParam{
						{Name: "pubkey", In: "path", Type: "string", Required: true, Description: "64-hex merchant pubkey being labeled"},
					},
					RequestBody: "Signed Nostr kind:1985 event JSON containing a [\"p\", \"<pubkey>\"] subject tag and an [\"l\", \"<tag>\", \"<namespace>\"] label tag.",
					Responses: []docsResponse{
						{Status: "201", Description: "Label accepted and stored"},
						{Status: "400", Description: "Malformed event, invalid signature, or mismatched subject"},
						{Status: "403", Description: "Optional NIP-98 signer does not match the kind:1985 author"},
					},
					Example: "curl -X POST \"$ACE_API/merchants/<merchant-pubkey>/tags\" \\\n  -H 'Content-Type: application/json' \\\n  --data '<signed-kind-1985-event-json>'",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/merchant/me/telemetry",
					Summary:     "Authenticated merchant telemetry",
					Description: "Returns the authenticated merchant's subscription tier, listing capacity usage, shopping-readiness checklist, WoT visibility score, and publication eligibility.",
					Auth:        "NIP-98 required",
					Access:      "Merchant-private",
					Responses: []docsResponse{
						{Status: "200", Description: "Merchant telemetry"},
						{Status: "401", Description: "Missing, expired, replayed, or invalid NIP-98 authentication"},
						{Status: "404", Description: "Authenticated profile is not yet indexed"},
					},
					Example:    "nak curl --sec <nsec-or-hex-key> \"$ACE_API/merchant/me/telemetry\"",
					Security:   []string{"NIP98"},
					SamplePath: "",
				},
			},
		},
		{
			ID:          "payments",
			Title:       "Payments, subscriptions, and pro access",
			Description: "L402 Lightning payment challenges and subscriber-included professional endpoints. Invoice minting requires a configured Lightning backend credential.",
			Endpoints: []docsEndpoint{
				{
					Method:      "POST",
					Path:        "/api/v1/subscriptions/upgrade",
					Summary:     "Upgrade merchant subscription",
					Description: "Without payment proof, returns HTTP 402 with an L402 macaroon and BOLT11 invoice. After paying, retry with the macaroon and preimage to atomically consume the challenge and create the entitlement.",
					Auth:        "L402; optional NIP-98 identity proof when configured",
					Access:      "L402 protected",
					RequestBody: "{\"pubkey\": \"<64-hex merchant pubkey>\", \"tier\": \"pro\"}",
					Responses: []docsResponse{
						{Status: "200", Description: "Subscription entitlement created or already active"},
						{Status: "400", Description: "Malformed body or unsupported tier"},
						{Status: "401", Description: "NIP-98 proof required or invalid"},
						{Status: "402", Description: "Initial L402 invoice challenge"},
						{Status: "503", Description: "Lightning payment rail unavailable"},
					},
					Example:  "curl -i -X POST \"$ACE_API/subscriptions/upgrade\" \\\n  -H 'Content-Type: application/json' \\\n  --data '{\"pubkey\":\"<64-hex-pubkey>\",\"tier\":\"pro\"}'\n\n# After paying the BOLT11 invoice, retry with:\n# Authorization: L402 <macaroon>:<hex-preimage>",
					Security: []string{"L402"},
				},
				{
					Method:      "POST",
					Path:        "/api/v1/placements/boost",
					Summary:     "Purchase promoted placement",
					Description: "Purchases a promoted slot when placement.promoted_slots.enabled is true in the active ruleset. Requires sufficient merchant WoT and L402 payment; otherwise returns the ruleset or payment error.",
					Auth:        "L402 plus signed merchant/body data as required by ruleset",
					Access:      "Ruleset capability placement:boost",
					RequestBody: "JSON object {\"coordinate\":\"30402:<merchant-pubkey>:<product-d>\",\"feed_scope\":\"favorites\"}. feed_scope is optional and defaults to all.",
					Responses: []docsResponse{
						{Status: "200", Description: "Placement recorded"},
						{Status: "402", Description: "L402 payment required"},
						{Status: "403", Description: "Promoted placements disabled or merchant below WoT floor"},
					},
					Example:  "curl -i -X POST \"$ACE_API/placements/boost\" \\\n  -H 'Content-Type: application/json' \\\n  --data '{\"coordinate\":\"30402:<merchant-pubkey>:<product-d>\",\"feed_scope\":\"favorites\"}'",
					Security: []string{"L402"},
				},
				{
					Method:      "GET",
					Path:        "/api/v1/payments/status/{paymentHash}",
					Summary:     "Poll payment status",
					Description: "Looks up a relay-issued 64-hex payment hash in Supabase and, when necessary, the configured Lightning backend. Arbitrary wallet probing is rejected.",
					Auth:        "Public for relay-issued payment hashes",
					Access:      "Payment rate limited",
					Params: []docsParam{
						{Name: "paymentHash", In: "path", Type: "string", Required: true, Description: "64-hex payment hash"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Payment status"},
						{Status: "502", Description: "Malformed/unknown relay payment hash or upstream Lightning lookup failure; the error text distinguishes the cause"},
						{Status: "503", Description: "Lightning payment rail unavailable"},
					},
					Example: "curl \"$ACE_API/payments/status/<64-hex-payment-hash>\"",
				},
				{
					Method:      "GET",
					Path:        "/api/v1/pro/wot/export",
					Summary:     "Export WoT dataset",
					Description: "Professional Web-of-Trust export. Active pro/enterprise subscribers can use NIP-98 for included access; other callers receive or redeem a per-call L402 challenge.",
					Auth:        "NIP-98 subscriber or L402",
					Access:      "subscriber_or_l402 by default",
					Params: []docsParam{
						{Name: "limit", In: "query", Type: "integer", Description: "Default 100, maximum 500"},
						{Name: "min_wot", In: "query", Type: "number", Description: "Minimum WoT score included in the export"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "WoT export payload"},
						{Status: "401", Description: "Subscriber NIP-98 authentication invalid"},
						{Status: "402", Description: "L402 payment required"},
						{Status: "503", Description: "Lightning payment rail unavailable"},
					},
					Example:  "curl -i \"$ACE_API/pro/wot/export\"",
					Security: []string{"NIP98", "L402"},
				},
				{
					Method:      "GET",
					Path:        "/api/v1/pro/feeds/firehose",
					Summary:     "Professional feed firehose",
					Description: "High-volume marketplace feed access. Active pro/enterprise subscribers can use NIP-98 for included access; other callers receive or redeem a per-call L402 challenge.",
					Auth:        "NIP-98 subscriber or L402",
					Access:      "subscriber_or_l402 by default",
					Params: []docsParam{
						{Name: "limit", In: "query", Type: "integer", Description: "Default 100, maximum 250"},
						{Name: "country", In: "query", Type: "string", Description: "ISO shopper country override"},
					},
					Responses: []docsResponse{
						{Status: "200", Description: "Firehose feed payload"},
						{Status: "401", Description: "Subscriber NIP-98 authentication invalid"},
						{Status: "402", Description: "L402 payment required"},
						{Status: "503", Description: "Lightning payment rail unavailable"},
					},
					Example:  "curl -i \"$ACE_API/pro/feeds/firehose\"",
					Security: []string{"NIP98", "L402"},
				},
			},
		},
		{
			ID:          "webhooks",
			Title:       "Server-to-server webhooks",
			Description: "Payment-provider callbacks. These are operator integration endpoints, not browser or client application APIs.",
			Endpoints: []docsEndpoint{
				{
					Method:      "POST",
					Path:        "/api/v1/webhooks/lnbits",
					Summary:     "LNBits payment webhook",
					Description: "Verifies the configured webhook secret in constant time, then requires cryptographic preimage/hash agreement or live backend invoice confirmation before marking a pending challenge settled.",
					Auth:        "X-Webhook-Secret plus payment proof",
					Access:      "LNBits server-to-server only",
					RequestBody: "LNBits payment webhook JSON containing payment hash/preimage metadata.",
					Responses: []docsResponse{
						{Status: "200", Description: "Webhook accepted or already processed"},
						{Status: "400", Description: "Malformed payload"},
						{Status: "401", Description: "Invalid webhook secret or payment proof"},
					},
					Example:  "curl -X POST \"$ACE_API/webhooks/lnbits\" \\\n  -H 'X-Webhook-Secret: <configured-secret>' \\\n  -H 'Content-Type: application/json' \\\n  --data '<lnbits-webhook-json>'",
					Security: []string{"WebhookSecret"},
				},
			},
		},
	}
}

func openAPIOperationID(method, path string) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(method))
	lastUnderscore := false
	for _, r := range path {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
			lastUnderscore = false
			continue
		}
		if !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_")
}
