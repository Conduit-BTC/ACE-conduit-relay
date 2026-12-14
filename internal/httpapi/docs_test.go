package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
)

func TestDocsHandlerServesSelfHostedAPIReference(t *testing.T) {
	cfg := testIndexConfig()
	for _, path := range []string{"/docs", "/docs/"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		NewDocsHandler(cfg).ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected %s to return 200, got %d", path, rr.Code)
		}
		if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Fatalf("expected HTML content type, got %q", ct)
		}
		body := rr.Body.String()
		for _, want := range []string{
			"Self-hosted API reference",
			"Endpoint reference",
			"/api/v1/feeds/search",
			"/api/v1/merchant/me/telemetry",
			"/api/v1/subscriptions/upgrade",
			"NIP-98 HTTP authentication",
			"L402 Lightning authentication",
			"WebSocket Nostr protocol",
			"Accepted Nostr event kinds",
			"wss://relay.example",
			"https://relay.example/api/v1",
			"OpenAPI JSON",
			"observer:me",
			"pricing_mode",
			"shipping_policy",
			"kind: 22242",
			"kind: 23195",
			"conduit_shipping_policy",
			"href=\"/favicon.ico\"",
			"href=\"/favicon.svg\"",
			"src=\"/logo.svg\"",
			"class=\"topbar\"",
			"class=\"hero-card\"",
			"Connection details",
			"--primary: #bb00ff",
			"--bg: #05001d",
			"theme-color\" content=\"#05001d",
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("expected docs page to contain %q", want)
			}
		}
		for _, unwanted := range []string{"github.com", "ace-conduit-relay.exe.xyz:3334", "wss://relay.example:3334", "#71d6ff", "#090d14", "data:image/svg+xml", "/webhooks/lnbits", "X-Webhook-Secret", "Server-to-server webhooks"} {
			if strings.Contains(body, unwanted) {
				t.Fatalf("docs page must not contain %q", unwanted)
			}
		}
	}
}

func TestDocsHandlerRejectsUnknownAndNonGetPaths(t *testing.T) {
	cfg := testIndexConfig()
	handler := NewDocsHandler(cfg)

	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "/docs/not-real", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("expected unknown docs path to return 404, got %d", missing.Code)
	}

	post := httptest.NewRecorder()
	handler.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/docs/", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected POST /docs/ to return 405, got %d", post.Code)
	}
}

func TestDocsOpenAPIDocument(t *testing.T) {
	cfg := testIndexConfig()
	req := httptest.NewRequest(http.MethodGet, "/docs/openapi.json", nil)
	rr := httptest.NewRecorder()
	NewDocsHandler(cfg).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected OpenAPI 200, got %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("expected JSON content type, got %q", ct)
	}

	var doc map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
		t.Fatalf("OpenAPI response is not JSON: %v", err)
	}
	if doc["openapi"] != "3.0.3" {
		t.Fatalf("unexpected OpenAPI version: %+v", doc["openapi"])
	}
	if doc["x-relay-websocket"] != "wss://relay.example" {
		t.Fatalf("unexpected relay WebSocket extension: %+v", doc["x-relay-websocket"])
	}
	servers, ok := doc["servers"].([]any)
	if !ok || len(servers) != 1 {
		t.Fatalf("expected one OpenAPI server, got %+v", doc["servers"])
	}
	server := servers[0].(map[string]any)
	if server["url"] != "https://relay.example/api/v1" {
		t.Fatalf("unexpected OpenAPI server URL: %+v", server["url"])
	}

	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatalf("missing paths object")
	}
	for _, path := range []string{
		"/health",
		"/feeds/favorites",
		"/feeds/search",
		"/feeds/events/{marketRef}/catalog",
		"/merchants/{pubkey}",
		"/merchant/me/telemetry",
		"/subscriptions/upgrade",
		"/pro/wot/export",
	} {
		if paths[path] == nil {
			t.Fatalf("expected OpenAPI path %s", path)
		}
	}
	if paths["/webhooks/lnbits"] != nil {
		t.Fatalf("internal operator webhook path must not be advertised in public OpenAPI spec")
	}

	search := paths["/feeds/search"].(map[string]any)["get"].(map[string]any)
	if search["operationId"] != "get_feeds_search" {
		t.Fatalf("unexpected search operationId: %+v", search["operationId"])
	}
	params := search["parameters"].([]any)
	foundScope := false
	for _, raw := range params {
		param := raw.(map[string]any)
		if param["name"] == "scope" {
			foundScope = true
			schema := param["schema"].(map[string]any)
			if schema["type"] != "string" {
				t.Fatalf("unexpected scope schema: %+v", schema)
			}
		}
	}
	if !foundScope {
		t.Fatalf("expected search scope parameter")
	}

	telemetry := paths["/merchant/me/telemetry"].(map[string]any)["get"].(map[string]any)
	if telemetry["security"] == nil {
		t.Fatalf("expected telemetry operation to advertise NIP-98 security")
	}
	upgrade := paths["/subscriptions/upgrade"].(map[string]any)["post"].(map[string]any)
	upBody, ok := upgrade["requestBody"].(map[string]any)
	if !ok {
		t.Fatalf("expected subscription upgrade request body")
	}
	upSchema := upBody["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	upProps, _ := upSchema["properties"].(map[string]any)
	if upProps["pubkey"] == nil || upProps["tier"] == nil {
		t.Fatalf("expected subscription upgrade schema to declare pubkey and tier properties, got %+v", upSchema)
	}

	boost := paths["/placements/boost"].(map[string]any)["post"].(map[string]any)
	boostResponses := boost["responses"].(map[string]any)
	if boostResponses["201"] == nil {
		t.Fatalf("expected /placements/boost to declare HTTP 201 response, got %+v", boostResponses)
	}

	following := paths["/feeds/following"].(map[string]any)["get"].(map[string]any)
	for _, raw := range following["parameters"].([]any) {
		p := raw.(map[string]any)
		if p["name"] == "pubkey" && p["required"] == true {
			t.Fatalf("expected /feeds/following pubkey query param to be optional when NIP-98 is used")
		}
	}

	// Verify NIP98_REQUIRE_ON_UPGRADE=true models both NIP-98 challenge and combined L402 + NIP98Header redemption
	cfgStrictUpgrade := testIndexConfig()
	cfgStrictUpgrade.NIP98RequireOnUpgrade = true
	strictRR := httptest.NewRecorder()
	NewDocsHandler(cfgStrictUpgrade).ServeHTTP(strictRR, httptest.NewRequest(http.MethodGet, "/docs/openapi.json", nil))
	var strictDoc map[string]any
	if err := json.Unmarshal(strictRR.Body.Bytes(), &strictDoc); err != nil {
		t.Fatalf("strict OpenAPI json decode failed: %v", err)
	}
	strictUpgrade := strictDoc["paths"].(map[string]any)["/subscriptions/upgrade"].(map[string]any)["post"].(map[string]any)
	strictSec := strictUpgrade["security"].([]any)
	if len(strictSec) != 3 {
		t.Fatalf("expected NIP98, NIP98Header, and L402+NIP98Header security alternatives when NIP98_REQUIRE_ON_UPGRADE=true, got %+v", strictSec)
	}
	secObj := strictSec[2].(map[string]any)
	if secObj["L402"] == nil || secObj["NIP98Header"] == nil {
		t.Fatalf("expected combined L402 + NIP98Header security requirement, got %+v", secObj)
	}
	if upSchema["required"] != nil {
		t.Fatalf("expected upgrade body schema not to reject valid tier-only bodies when pubkey is in query/NIP-98, got %+v", upSchema["required"])
	}
	tierProp := upProps["tier"].(map[string]any)
	if tierProp["default"] != nil {
		t.Fatalf("expected upgrade body tier property not to set default that overrides ?tier= query param")
	}

	if strings.Contains(rr.Body.String(), "github.com") || strings.Contains(rr.Body.String(), ":3334") {
		t.Fatalf("OpenAPI document leaked private repository links or explicit test port")
	}
}

func TestRelayHTTPBaseURL(t *testing.T) {
	tests := map[string]string{
		"wss://relay.example":         "https://relay.example",
		"wss://relay.example/":        "https://relay.example",
		"wss://relay.example/nostr":   "https://relay.example",
		"ws://localhost:3334":         "http://localhost:3334",
		"ws://localhost:3334/ws":      "http://localhost:3334",
		"https://relay.example":       "https://relay.example",
		"https://relay.example/nostr": "https://relay.example",
	}
	for input, want := range tests {
		if got := config.RelayHTTPBaseURL(input); got != want {
			t.Fatalf("RelayHTTPBaseURL(%q)=%q, want %q", input, got, want)
		}
	}
}
