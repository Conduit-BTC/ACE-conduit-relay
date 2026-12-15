package relay

import (
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
)

func TestBuildFilterSQL_ExcludesKindsBeforeLimit(t *testing.T) {
	pk := nostr.GetPublicKey(nostr.Generate())
	q, args := buildFilterSQL("SELECT id FROM public.nostr_events", nostr.Filter{Authors: []nostr.PubKey{pk}, Limit: 1}, true, privateMessageKinds())
	where := strings.Index(q, "kind <> ALL($2)")
	order := strings.Index(q, "ORDER BY")
	if where < 0 || order < 0 || where > order {
		t.Fatalf("expected private-kind exclusion in WHERE before ORDER BY/LIMIT: %s", q)
	}
	excluded, ok := args[1].([]int)
	if !ok || len(excluded) != len(privateMessageKinds()) {
		t.Fatalf("unexpected exclusion args: %#v", args)
	}
	for _, k := range []nostr.Kind{domain.KindGiftWrap, domain.KindLegacyDM, domain.KindNIP47Request, domain.KindNIP46Bunker} {
		found := false
		for _, v := range excluded {
			found = found || v == int(k)
		}
		if !found {
			t.Fatalf("private kind %d missing from exclusion list", k)
		}
	}

	q, _ = buildFilterSQL("SELECT id FROM public.nostr_events", nostr.Filter{Limit: 1}, true, nil)
	if strings.Contains(q, "<> ALL") {
		t.Fatalf("authenticated queries must not exclude kinds: %s", q)
	}
}
