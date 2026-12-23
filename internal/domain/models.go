package domain

import "fiatjaf.com/nostr"

const (
	KindProfile           nostr.Kind = 0
	KindContacts          nostr.Kind = 3
	KindLegacyDM          nostr.Kind = 4
	KindDeletion          nostr.Kind = 5
	KindReaction          nostr.Kind = 7
	KindSeal              nostr.Kind = 13
	KindChatMessage       nostr.Kind = 14
	KindFileMessage       nostr.Kind = 15
	KindOrderMessage      nostr.Kind = 16
	KindPaymentReceipt    nostr.Kind = 17
	KindGiftWrap          nostr.Kind = 1059
	KindComment           nostr.Kind = 1111
	KindReport            nostr.Kind = 1984
	KindLabel             nostr.Kind = 1985
	KindZapRequest        nostr.Kind = 9734
	KindZapReceipt        nostr.Kind = 9735
	KindRelayList         nostr.Kind = 10002
	KindDMRelayList       nostr.Kind = 10050
	KindBlossomServerList nostr.Kind = 10063
	KindCtxVMServer       nostr.Kind = 11316
	KindCtxVMToolsList    nostr.Kind = 11317
	KindNIP47Info         nostr.Kind = 13194
	KindRelayAuth         nostr.Kind = 22242
	KindNIP47Request      nostr.Kind = 23194
	KindNIP47Response     nostr.Kind = 23195
	KindNIP46Bunker       nostr.Kind = 24133
	KindBlossomAuth       nostr.Kind = 24242
	KindCtxVMEphemeral    nostr.Kind = 25910
	KindNIP98HTTPAuth     nostr.Kind = 27235
	KindAppData           nostr.Kind = 30078
	KindNIP85UserAssert   nostr.Kind = 30382
	KindProductListing    nostr.Kind = 30402
	KindProductCollection nostr.Kind = 30405
	KindShippingOption    nostr.Kind = 30406
	KindEventMarket       nostr.Kind = 30409
	KindMerchantBooth     nostr.Kind = 30410
	KindCalendarDate      nostr.Kind = 31922
	KindCalendarTime      nostr.Kind = 31923
	KindCalendarSeries    nostr.Kind = 31924
	KindCalendarRSVP      nostr.Kind = 31925
	KindAppRecommendation nostr.Kind = 31989
	KindAppHandler        nostr.Kind = 31990
)

type ProductImage struct {
	URL        string `json:"url"`
	Dimensions string `json:"dimensions,omitempty"`
	Order      int    `json:"order"`
}

type ShippingRef struct {
	Coordinate string  `json:"coordinate"`
	ExtraCost  float64 `json:"extra_cost,omitempty"`
}

type ParsedProfile struct {
	Pubkey               string         `json:"pubkey"`
	Npub                 string         `json:"npub"`
	Name                 string         `json:"name,omitempty"`
	DisplayName          string         `json:"display_name,omitempty"`
	About                string         `json:"about,omitempty"`
	Picture              string         `json:"picture,omitempty"`
	Banner               string         `json:"banner,omitempty"`
	Website              string         `json:"website,omitempty"`
	NIP05                string         `json:"nip05,omitempty"`
	LUD16                string         `json:"lud16,omitempty"`
	PaymentPreference    string         `json:"payment_preference"`
	LinkedSocialPubkey   string         `json:"linked_social_pubkey,omitempty"`
	MerchantCategories   []string       `json:"merchant_categories,omitempty"`
	ServiceAreas         []string       `json:"service_areas,omitempty"`
	SupportedFulfillment []string       `json:"supported_fulfillment,omitempty"`
	ReturnPolicy         string         `json:"return_policy,omitempty"`
	CancellationPolicy   string         `json:"cancellation_policy,omitempty"`
	FulfillmentTerms     string         `json:"fulfillment_terms,omitempty"`
	OpeningHours         map[string]any `json:"opening_hours,omitempty"`
	HasCompleteProfile   bool           `json:"has_complete_profile"`
	HasValidLUD16        bool           `json:"has_valid_lud16"`
	CreatedAt            int64          `json:"created_at"`
}

type ParsedWoTAssertion struct {
	ObserverPubkey string
	SubjectPubkey  string
	Rank           int
	Score          float64
	Followers      int
	Muters         int
	Reports        int
	ZapSatsRecd    int64
	CreatedAt      int64
}

type ParsedShippingOption struct {
	Coordinate        string
	EventID           string
	Pubkey            string
	DTag              string
	Title             string
	Description       string
	Service           string
	HasFlatPrice      bool
	BasePriceAmount   float64
	BasePriceCurrency string
	Carrier           string
	Countries         []string
	Regions           []string
	DurationMin       *int
	DurationMax       *int
	DurationUnit      string
	PickupLocation    string
	Geohash           string
	Constraints       map[string]any
	CreatedAt         int64
}

type ParsedProductListing struct {
	Coordinate            string
	EventID               string
	Pubkey                string
	DTag                  string
	Title                 string
	Summary               string
	Content               string
	ProductType           string
	ProductFormat         string
	ParentCoordinate      string
	CollectionCoordinates []string
	Visibility            string
	Status                string
	Stock                 *int
	PriceAmount           float64
	PriceCurrency         string
	PriceFrequency        string
	Images                []ProductImage
	ImageURLs             []string
	Specs                 map[string]string
	WeightValue           *float64
	WeightUnit            string
	Dimensions            string
	Location              string
	Geohash               string
	Categories            []string
	ShippingRefs          []ShippingRef
	SupportsPickup        bool
	HasImages             bool
	HasValidVariants      bool
	HasValidFulfillment   bool
	ReadinessScore        float64
	CreatedAt             int64
}

type AdmittedMerchant struct {
	Pubkey      string `json:"pubkey"`
	Handoff     string `json:"handoff,omitempty"`
	PickupLabel string `json:"pickup_label,omitempty"`
}

type ParsedCalendarOccurrence struct {
	Coordinate        string
	EventID           string
	OrganizerPubkey   string
	Kind              int
	DTag              string
	Title             string
	Summary           string
	Description       string
	StartTS           *int64
	EndTS             *int64
	StartDate         string // kind:31922 only, YYYY-MM-DD
	EndDate           string // kind:31922 only, exclusive; "" when omitted
	Timezone          string
	Location          string
	Geohash           string
	Status            string
	MemberCoordinates []string
	CreatedAt         int64
}

type ParsedEventMarket struct {
	Coordinate         string
	EventID            string
	OrganizerPubkey    string
	DTag               string
	Title              string
	Description        string
	Status             string
	ScheduleCoordinate string
	CollectionMode     string
	CollectionPolicy   string
	CollectionRateBPS  int
	CollectionTerms    string
	AdmittedMerchants  []AdmittedMerchant
	AdmittedPubkeys    []string
	CreatedAt          int64
}

type ParsedBoothOffer struct {
	ProductCoordinate      string
	Quantity               *int
	OverridePriceAmount    *float64
	OverridePriceCurrency  string
	OverridePriceFrequency string
}

type ParsedMerchantBooth struct {
	Coordinate           string
	EventID              string
	MerchantPubkey       string
	DTag                 string
	MarketCoordinate     string
	OccurrenceCoordinate string
	OccurrenceEventID    string
	TermsHash            string
	Status               string
	HandoffMode          string
	PickupLabel          string
	CollectionMode       string
	CollectionPolicy     string
	CollectionRateBPS    *int
	CollectionTerms      string
	Offers               []ParsedBoothOffer
	CreatedAt            int64
}
