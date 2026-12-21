package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/domain"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

func TestFeedAppAuthentication(t *testing.T) {
	app, other := nostr.Generate(), nostr.Generate()
	t.Setenv("CONDUIT_FEED_APP_PUBKEYS", nip19.EncodeNpub(app.Public())+",invalid")
	cfg := config.Load()
	cfg.NIP98AuthEnabled = false
	cfg.ConduitAppAPIKeys = map[string]struct{}{"legacy": {}}
	cfg.MonetizationRulesPath = "../../config/monetization_rules.json"
	eng := rules.NewEngine(cfg)
	router := NewRouter(Dependencies{Cfg: cfg, Rules: eng})
	const feed = "https://example.com/api/v1/pro/feeds/firehose"
	proof := func(sk nostr.SecretKey, url string) string {
		ev := nostr.Event{Kind: domain.KindNIP98HTTPAuth, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", url}, {"method", "GET"}}}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(ev)
		return "Nostr " + base64.StdEncoding.EncodeToString(raw)
	}
	get := func(url, appProof string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("X-Conduit-App-Auth", appProof)
		req.Header.Set("X-Conduit-App-Key", "legacy")
		req.Header.Set("X-Dev-Pubkey", app.Public().Hex())
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("status=%d want %d: %s", res.Code, want, res.Body.String())
		}
	}
	// Legacy app secrets and development user identity never waive a fee.
	get(feed, "", 503)
	get(feed, proof(other, feed), 503)
	signed := proof(app, feed)
	get(feed+"?limit=1", signed, 401)
	get(feed, signed, 200)
	get(feed, signed, 401)
	if err := eng.LoadFromJSON([]byte(`{"capabilities":{"feed:firehose":{"enabled":false,"access_mode":"app_or_l402","price_sats":25}}}`), "test"); err != nil {
		t.Fatal(err)
	}
	get(feed+"?limit=2", proof(app, feed+"?limit=2"), 403)
}
