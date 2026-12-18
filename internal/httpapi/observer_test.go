package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

func TestSearchObserverResponse(t *testing.T) {
	root, personal := strings.Repeat("1", 64), strings.Repeat("2", 64)
	cfg := &config.Config{ConduitRootObserverPubkey: root}
	d := Dependencies{Cfg: cfg, BS: brainstorm.NewService(cfg, nil, nil), Rules: rules.NewEngine(cfg)}
	search := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		d.handleSearchFeed(rec, httptest.NewRequest(http.MethodGet, "/api/v1/feeds/search?scope=merchants&"+query, nil))
		return rec
	}
	if res := search("observer=me"); res.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated observer=me: %d", res.Code)
	}
	if res := search("observer=" + personal + "&q=observer:" + root); res.Code != http.StatusBadRequest {
		t.Fatalf("conflicting observers: %d", res.Code)
	}
	for _, query := range []string{"observer=" + personal, "q=tea+observer:" + personal, "q=observer:me"} {
		if res := search(query); res.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s: %d", query, res.Code)
		}
	}
	res := search("observer=" + root)
	var result map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if res.Code != http.StatusOK || result["observer_pubkey"] != root || result["observer_fallback"] == true {
		t.Fatalf("unexpected default response: %s", res.Body.String())
	}
}
