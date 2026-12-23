package domain

import (
	"testing"

	"fiatjaf.com/nostr"
)

func TestEventTermsHashSpecVectors(t *testing.T) {
	for name, tc := range map[string]struct{ got, want string }{
		"timed direct": {
			ComputeEventTermsHash(1795651200, 1795654800, "https://live.example/river", "", "", 0),
			"6b6dc02f2ba80cde1db0e594b4845dc61d62144436b1d0daa0c2e842bc5d1b36",
		},
		"unescaped ampersand": {
			ComputeEventTermsHash(1795651200, 1795654800, "https://live.example/watch?v=1&ep=12", "custodial", "optional", 500),
			"5d988f6e5421010a9089ddafd8a848a632b369c8e14591efa56f0ae6bfcc41d3",
		},
		"all-day without end": {
			ComputeAllDayEventTermsHash("2026-12-05", "", "Hall A & B", "custodial", "required", 1000),
			"efef1e35b6352357df895feabd4e69c6fbcfcf41a11fe0d4eb864a4d8dc59ed3",
		},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: got %s, want %s", name, tc.got, tc.want)
		}
	}
}

func TestParseAllDayOccurrence(t *testing.T) {
	parse := func(tags ...nostr.Tag) (*ParsedCalendarOccurrence, error) {
		return ParseCalendarOccurrence(nostr.Event{Kind: KindCalendarDate, Tags: append(nostr.Tags{{"d", "fair"}, {"title", "Fair"}}, tags...)})
	}
	occ, err := parse(nostr.Tag{"start", "2026-12-05"})
	if err != nil {
		t.Fatal(err)
	}
	// 2026-12-05 begins at 2026-12-04T10:00Z in UTC+14 and ends at 2026-12-06T12:00Z in UTC-12.
	if occ.StartDate != "2026-12-05" || *occ.StartTS != 1796378400 || *occ.EndTS != 1796558400 {
		t.Fatalf("unexpected all-day window: %+v start=%d end=%d", occ, *occ.StartTS, *occ.EndTS)
	}
	explicit, err := parse(nostr.Tag{"start", "2026-12-05"}, nostr.Tag{"end", "2026-12-06"})
	if err != nil || *explicit.EndTS != *occ.EndTS {
		t.Fatalf("expected an exclusive end date to match the omitted form: %+v %v", explicit, err)
	}
	for _, bad := range [][]nostr.Tag{{}, {{"start", "1795651200"}}, {{"start", "2026-12-05"}, {"end", "2026-12-05"}}} {
		if _, err := parse(bad...); err == nil {
			t.Errorf("expected %v to be rejected", bad)
		}
	}
}

func TestMarketAndBoothTagRules(t *testing.T) {
	org, merch := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	occ, mkt := "31923:"+org.Hex()+":ep", "30409:"+org.Hex()+":m"
	foreign := "31923:" + merch.Hex() + ":ep"
	product := "30402:" + merch.Hex() + ":mug"

	with := func(base nostr.Tags, replace nostr.Tags) nostr.Tags {
		out := nostr.Tags{}
		for _, tag := range base {
			keep := true
			for _, rep := range replace {
				keep = keep && rep[0] != tag[0]
			}
			if keep {
				out = append(out, tag)
			}
		}
		for _, rep := range replace {
			if len(rep) > 1 {
				out = append(out, rep)
			}
		}
		return out
	}

	market := nostr.Tags{{"d", "m"}, {"title", "Market"}, {"status", "open"}, {"schedule", occ}, {"a", occ}}
	for name, tc := range map[string]struct {
		replace nostr.Tags
		ok      bool
	}{
		"valid":                 {nil, true},
		"explicit direct":       {nostr.Tags{{"collection", "direct", "optional", "0", ""}}, true},
		"split extension":       {nostr.Tags{{"collection", "split", "optional", "500", "5%"}}, true},
		"direct with fee":       {nostr.Tags{{"collection", "direct", "optional", "500", ""}}, false},
		"missing status":        {nostr.Tags{{"status"}}, false},
		"unknown status":        {nostr.Tags{{"status", "paused"}}, false},
		"missing a copy":        {nostr.Tags{{"a"}}, false},
		"foreign schedule":      {nostr.Tags{{"schedule", foreign}, {"a", foreign}}, false},
		"repeated status":       {nostr.Tags{{"status", "open"}, {"status", "closed"}}, false},
		"legacy event_market":   {nostr.Tags{{"schedule"}, {"status"}, {"event_market", "3", "open"}}, true},
		"unrelated a tag first": {nostr.Tags{{"a", foreign}, {"a", occ}}, true},
	} {
		parsed, err := ParseEventMarket(nostr.Event{Kind: KindEventMarket, PubKey: org, Tags: with(market, tc.replace)})
		if (err == nil) != tc.ok {
			t.Errorf("market %s: err=%v", name, err)
		} else if tc.ok && parsed.ScheduleCoordinate != occ {
			t.Errorf("market %s: schedule=%q", name, parsed.ScheduleCoordinate)
		}
	}

	booth := nostr.Tags{
		{"d", MerchantBoothDTag(mkt, occ)}, {"market", mkt}, {"occurrence", occ}, {"a", mkt}, {"a", occ},
		{"terms_hash", ComputeEventTermsHash(1, 2, "", "", "", 0)}, {"status", "accepted"}, {"item", product, "5"},
	}
	for name, tc := range map[string]struct {
		replace nostr.Tags
		ok      bool
		offers  int
	}{
		"valid":                {nil, true, 1},
		"readable d":           {nostr.Tags{{"d", "m:ep"}}, false, 0},
		"missing a copy":       {nostr.Tags{{"a", mkt}}, false, 0},
		"missing status":       {nostr.Tags{{"status"}}, false, 0},
		"foreign occurrence":   {nostr.Tags{{"d", MerchantBoothDTag(mkt, foreign)}, {"occurrence", foreign}, {"a", mkt}, {"a", foreign}}, false, 0},
		"malformed collection": {nostr.Tags{{"collection", "custodial", "required"}}, false, 0},
		"empty price amount":   {nostr.Tags{{"item", product, "5", "", "USD"}}, true, 0},
		"price sans currency":  {nostr.Tags{{"item", product, "5", "24.00"}}, true, 0},
		"free":                 {nostr.Tags{{"item", product, "5", "0", "USD"}}, true, 1},
	} {
		parsed, err := ParseMerchantBooth(nostr.Event{Kind: KindMerchantBooth, PubKey: merch, Tags: with(booth, tc.replace)})
		if (err == nil) != tc.ok {
			t.Errorf("booth %s: err=%v", name, err)
		} else if tc.ok && len(parsed.Offers) != tc.offers {
			t.Errorf("booth %s: offers=%d, want %d", name, len(parsed.Offers), tc.offers)
		}
	}
}
