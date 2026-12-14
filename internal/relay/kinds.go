package relay

import (
	"sort"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

type MarketplaceKindInfo struct {
	Kind        int
	Name        string
	Description string
}

var acceptedMarketplaceKindInfos = []MarketplaceKindInfo{
	{Kind: int(domain.KindProfile), Name: "Profile", Description: "Buyer, merchant, and organizer metadata"},
	{Kind: int(domain.KindContacts), Name: "Contacts", Description: "Follow lists used for following feeds"},
	{Kind: int(domain.KindLegacyDM), Name: "Legacy direct message", Description: "NIP-04 legacy direct messages"},
	{Kind: int(domain.KindDeletion), Name: "Deletion", Description: "NIP-09 author-only deletion requests"},
	{Kind: int(domain.KindReaction), Name: "Reaction", Description: "Marketplace reactions and social signals"},
	{Kind: int(domain.KindSeal), Name: "Seal", Description: "NIP-59 signed encrypted seal"},
	{Kind: int(domain.KindChatMessage), Name: "Chat message", Description: "NIP-17 buyer-merchant chat message"},
	{Kind: int(domain.KindFileMessage), Name: "File message", Description: "NIP-17 encrypted file attachment metadata"},
	{Kind: int(domain.KindOrderMessage), Name: "Order message", Description: "Gamma / Open Markets order and status message"},
	{Kind: int(domain.KindPaymentReceipt), Name: "Payment receipt", Description: "Gamma / Open Markets order payment receipt"},
	{Kind: int(domain.KindGiftWrap), Name: "Gift wrap", Description: "NIP-59 private order/receipt envelopes"},
	{Kind: int(domain.KindComment), Name: "Comment", Description: "Marketplace comments"},
	{Kind: int(domain.KindReport), Name: "Report", Description: "Moderation reports"},
	{Kind: int(domain.KindLabel), Name: "Label", Description: "NIP-32 merchant and product labels"},
	{Kind: int(domain.KindZapRequest), Name: "Zap request", Description: "NIP-57 Lightning zap request"},
	{Kind: int(domain.KindZapReceipt), Name: "Zap receipt", Description: "Lightning zap receipts"},
	{Kind: int(domain.KindRelayList), Name: "Relay list", Description: "NIP-65 relay metadata"},
	{Kind: int(domain.KindDMRelayList), Name: "DM relay list", Description: "Private-message relay metadata"},
	{Kind: int(domain.KindBlossomServerList), Name: "Blossom server list", Description: "Media-server metadata"},
	{Kind: int(domain.KindCtxVMServer), Name: "ContextVM server", Description: "CEP-6 server announcement; relay key only"},
	{Kind: int(domain.KindCtxVMToolsList), Name: "ContextVM tools", Description: "CEP-6 tools announcement; relay key only"},
	{Kind: int(domain.KindNIP47Info), Name: "Wallet Connect info", Description: "NIP-47 wallet service capability announcement"},
	{Kind: int(domain.KindNIP47Request), Name: "Wallet Connect request", Description: "NIP-47 Nostr Wallet Connect request"},
	{Kind: int(domain.KindNIP47Response), Name: "Wallet Connect response", Description: "NIP-47 Nostr Wallet Connect response"},
	{Kind: int(domain.KindNIP46Bunker), Name: "Remote signer", Description: "NIP-46 remote signer message"},
	{Kind: int(domain.KindBlossomAuth), Name: "Blossom upload auth", Description: "BUD-01/02 Blossom media upload authorization"},
	{Kind: int(domain.KindCtxVMEphemeral), Name: "ContextVM transport", Description: "CEP-8 ephemeral MCP JSON-RPC transport"},
	{Kind: int(domain.KindAppData), Name: "App data", Description: "NIP-78 merchant and shopper app settings"},
	{Kind: int(domain.KindNIP85UserAssert), Name: "WoT assertion", Description: "NIP-85 assertion; trusted Brainstorm signers only"},
	{Kind: int(domain.KindProductListing), Name: "Product listing", Description: "NIP-99/Open Markets product or service"},
	{Kind: int(domain.KindProductCollection), Name: "Product collection", Description: "NIP-99/Open Markets collection"},
	{Kind: int(domain.KindShippingOption), Name: "Shipping option", Description: "NIP-99/Open Markets fulfillment policy"},
	{Kind: int(domain.KindEventMarket), Name: "Event market", Description: "Three-layer event-market roster"},
	{Kind: int(domain.KindMerchantBooth), Name: "Merchant booth", Description: "Event-market booth and stock terms"},
	{Kind: int(domain.KindCalendarDate), Name: "Calendar date", Description: "NIP-52 date-based occurrence"},
	{Kind: int(domain.KindCalendarTime), Name: "Calendar time", Description: "NIP-52 time-based occurrence"},
	{Kind: int(domain.KindCalendarSeries), Name: "Calendar series", Description: "NIP-52 recurring occurrence series"},
	{Kind: int(domain.KindCalendarRSVP), Name: "Calendar RSVP", Description: "NIP-52 event RSVP"},
	{Kind: int(domain.KindAppRecommendation), Name: "App recommendation", Description: "NIP-89 app recommendation"},
	{Kind: int(domain.KindAppHandler), Name: "App handler", Description: "NIP-89 app handler metadata"},
}

var allowedMarketplaceKinds = func() map[nostr.Kind]bool {
	out := make(map[nostr.Kind]bool, len(acceptedMarketplaceKindInfos))
	for _, info := range acceptedMarketplaceKindInfos {
		out[nostr.Kind(info.Kind)] = true
	}
	return out
}()

func AcceptedMarketplaceKinds() []MarketplaceKindInfo {
	out := make([]MarketplaceKindInfo, len(acceptedMarketplaceKindInfos))
	copy(out, acceptedMarketplaceKindInfos)
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}
