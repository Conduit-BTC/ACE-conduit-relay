package httpapi

import (
	"encoding/json"
	"html/template"
	"net/http"
	"strings"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/relay"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
)

type docsPageData struct {
	RelayName        string
	RelayDescription string
	RelayServiceURL  string
	HTTPBaseURL      string
	APIBaseURL       string
	DocsURL          string
	RelayPubkey      string
	NIP42Enabled     bool
	NIP42Mode        string
	NIP98Enabled     bool
	EndpointCount    int
	Groups           []docsGroup
	AcceptedKinds    []relay.MarketplaceKindInfo
}

const docsPageCSS = `
    details.endpoint { border: 1px solid var(--line); border-radius: var(--radius); background: rgb(5 0 29 / 88%); margin: .75rem 0; overflow: hidden; }
    details.endpoint summary { cursor: pointer; display: grid; grid-template-columns: 4.5rem minmax(14rem, 1.2fr) 1fr auto; gap: .7rem; align-items: center; padding: .8rem .9rem; list-style: none; }
    details.endpoint summary::-webkit-details-marker { display: none; }
    details.endpoint[open] summary { border-bottom: 1px solid var(--line); background: var(--surface-2); }
    details.endpoint[open] summary::after { content: "collapse"; justify-self: end; color: var(--muted); font-size: .78rem; text-transform: uppercase; letter-spacing: .07em; }
    details.endpoint:not([open]) summary::after { content: "expand"; justify-self: end; color: var(--muted); font-size: .78rem; text-transform: uppercase; letter-spacing: .07em; }
    .method { display: inline-flex; justify-content: center; border-radius: .45rem; padding: .24rem .45rem; font-weight: 800; font-size: .78rem; letter-spacing: .06em; }
    .method.get { color: #05001d; background: var(--accent-soft); }
    .method.post { color: #05001d; background: var(--orange); }
    .endpoint-path { border: 0; background: transparent; padding: 0; color: var(--accent-soft); font-weight: 700; }
    .endpoint-summary { color: var(--muted); }
    .endpoint-body { padding: 1rem; }
    .badge-row { display: flex; flex-wrap: wrap; gap: .35rem; margin: .55rem 0 .85rem; }
    .toc { display: flex; flex-wrap: wrap; gap: .45rem; margin-top: .7rem; }
    .toc a { border: 1px solid var(--line); border-radius: 999px; padding: .3rem .65rem; background: var(--surface); }
    .toc a:hover { border-color: rgb(187 0 255 / 55%); color: var(--text); }
    pre { overflow-x: auto; white-space: pre-wrap; overflow-wrap: anywhere; color: var(--accent-soft); background: var(--bg); border: 1px solid var(--line); border-radius: .65rem; padding: .8rem; }
    pre code { border: 0; background: transparent; padding: 0; color: inherit; }
    h3 { margin: 1.1rem 0 .45rem; }
    h4 { margin: .9rem 0 .35rem; color: var(--muted); font-size: .86rem; text-transform: uppercase; letter-spacing: .06em; }
    .two-col { display: grid; grid-template-columns: repeat(auto-fit, minmax(280px, 1fr)); gap: 1rem; }
    @media (max-width: 760px) { details.endpoint summary { grid-template-columns: 4.2rem 1fr; } .endpoint-summary { grid-column: 2; } details.endpoint summary::after { display: none; } }
`

var docsTemplate = template.Must(template.New("docs").Funcs(template.FuncMap{
	"lower": strings.ToLower,
}).Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.RelayName}} API Documentation</title>
  <link rel="icon" href="/favicon.ico" sizes="any">
  <link rel="icon" type="image/svg+xml" href="/favicon.svg">
  <meta name="theme-color" content="#05001d">
  <style>` + sharedPageCSS + docsPageCSS + `</style>
</head>
<body>
  <nav class="topbar" aria-label="Primary">
    <div class="topbar-inner">
      <a class="brand" href="/" aria-label="ACE Conduit Relay home">
        <img src="/logo.svg" alt="Conduit" width="94" height="28">
        <span class="brand-divider" aria-hidden="true"></span>
        <span class="brand-label">Relay</span>
      </a>
      <div class="topnav">
        <a href="/">Home</a>
        <a href="/docs/" aria-current="page">Docs</a>
        <a href="/api/v1/health">Health</a>
      </div>
    </div>
  </nav>

  <header class="hero">
    <div class="hero-copy">
      <div class="eyebrow">Self-hosted API reference</div>
      <h1>{{.RelayName}} documentation</h1>
      <p class="lede">REST, WebSocket, authentication, payment, and event-kind documentation served directly by this relay. No private repository or external documentation service is required.</p>
      <div class="actions">
        <a class="button primary" href="/docs/openapi.json">OpenAPI JSON</a>
        <a class="button" href="/">Relay home</a>
        <a class="button" href="/api/v1/health">Live health</a>
      </div>
    </div>
    <aside class="hero-card" id="quickstart" aria-labelledby="quickstart-title">
      <div class="hero-card-head">
        <h2 id="quickstart-title">Connection details</h2>
        <span class="status"><span class="status-dot" aria-hidden="true"></span>{{.EndpointCount}} endpoints</span>
      </div>
      <dl>
        <dt>REST base</dt><dd><code>{{.APIBaseURL}}</code></dd>
        <dt>WebSocket</dt><dd><code>{{.RelayServiceURL}}</code></dd>
        <dt>OpenAPI</dt><dd><a href="/docs/openapi.json"><code>{{.DocsURL}}openapi.json</code></a></dd>
        <dt>Relay pubkey</dt><dd>{{if .RelayPubkey}}<code>{{.RelayPubkey}}</code>{{else}}<span class="muted">not configured</span>{{end}}</dd>
        <dt>Auth</dt><dd>{{if .NIP42Enabled}}<span class="pill">NIP-42 · {{.NIP42Mode}}</span>{{else}}<span class="pill warning">NIP-42 disabled</span>{{end}}{{if .NIP98Enabled}}<span class="pill">NIP-98 REST</span>{{else}}<span class="pill warning">NIP-98 disabled</span>{{end}}</dd>
      </dl>
      <pre class="snippet"><code>export ACE_API={{.APIBaseURL}}</code></pre>
      <p class="muted small">NIP-42 authentication must be signed for the exact WebSocket URL above.</p>
    </aside>
  </header>

  <main>
    <section id="endpoint-reference">
      <h2>Endpoint reference</h2>
      <p class="muted">{{.EndpointCount}} documented REST operations. Expand an operation for parameters, request bodies, response behavior, and examples. Public GET examples include a live link where a representative unauthenticated request is useful.</p>
      <nav class="toc" aria-label="Endpoint sections">
        {{range .Groups}}<a href="#{{.ID}}">{{.Title}}</a>{{end}}
        <a href="#authentication">Authentication</a>
        <a href="#websocket">WebSocket</a>
        <a href="#event-kinds">Event kinds</a>
      </nav>
    </section>

    {{range .Groups}}
    <section id="{{.ID}}">
      <h2>{{.Title}}</h2>
      <p class="muted">{{.Description}}</p>
      {{range .Endpoints}}
      <details class="endpoint">
        <summary>
          <span class="method {{lower .Method}}">{{.Method}}</span>
          <code class="endpoint-path">{{.Path}}</code>
          <span class="endpoint-summary">{{.Summary}}</span>
        </summary>
        <div class="endpoint-body">
          <p>{{.Description}}</p>
          <div class="badge-row">
            <span class="pill">auth: {{.Auth}}</span>
            <span class="pill">access: {{.Access}}</span>
          </div>
          {{if .SamplePath}}<p><a class="button" href="{{.SamplePath}}">Open live GET example</a></p>{{end}}
          {{if .Params}}
          <h4>Parameters</h4>
          <table>
            <thead><tr><th>Name</th><th>In</th><th>Type</th><th>Required</th><th>Description</th></tr></thead>
            <tbody>{{range .Params}}<tr><td><code>{{.Name}}</code></td><td>{{.In}}</td><td>{{.Type}}</td><td>{{if .Required}}yes{{else}}no{{end}}</td><td>{{.Description}}{{if .Enum}}<br><span class="muted">values: {{range .Enum}}<code>{{.}}</code> {{end}}</span>{{end}}</td></tr>{{end}}</tbody>
          </table>
          {{end}}
          {{if .RequestBody}}<h4>Request body</h4><p>{{.RequestBody}}</p>{{end}}
          {{if .Responses}}
          <h4>Responses</h4>
          <table>
            <thead><tr><th>Status</th><th>Meaning</th></tr></thead>
            <tbody>{{range .Responses}}<tr><td><code>{{.Status}}</code></td><td>{{.Description}}</td></tr>{{end}}</tbody>
          </table>
          {{end}}
          {{if .Example}}<h4>Example</h4><pre><code>{{.Example}}</code></pre>{{end}}
        </div>
      </details>
      {{end}}
    </section>
    {{end}}

    <section id="authentication">
      <h2>Authentication and payment proofs</h2>
      <div class="two-col">
        <div class="card">
          <h3>NIP-98 HTTP authentication</h3>
          <p>Protected REST endpoints accept either <code>Authorization: Nostr &lt;base64-kind-27235&gt;</code> or <code>X-Nostr-Auth: Nostr &lt;base64-kind-27235&gt;</code>. The signed event must match the exact host, path, query string, and HTTP method, include a current timestamp, and include a SHA-256 payload tag when a request body is present.</p>
          <p>Every kind:27235 event ID is single-use. <code>nak curl</code> can generate the header automatically:</p>
          <pre><code>nak curl --sec &lt;nsec-or-hex-key&gt; "$ACE_API/merchant/me/telemetry"</code></pre>
        </div>
        <div class="card">
          <h3>L402 Lightning authentication</h3>
          <p>Paywalled endpoints first return <code>402 Payment Required</code> with a <code>WWW-Authenticate: L402</code> challenge containing a macaroon and BOLT11 invoice. After paying, retry with:</p>
          <pre><code>Authorization: L402 &lt;macaroon&gt;:&lt;hex-preimage&gt;</code></pre>
          <p>Payment tokens are bound to capability, amount, expiry, and optional pubkey caveats, then consumed atomically so they cannot be replayed across endpoints.</p>
        </div>
      </div>
    </section>

    <section id="websocket">
      <h2>WebSocket Nostr protocol</h2>
      <p>Connect Nostr clients to <code>{{.RelayServiceURL}}</code>. The same origin serves NIP-11 metadata when requested with <code>Accept: application/nostr+json</code> and serves this documentation only for ordinary browser requests below <code>/docs/</code>.</p>
      <table>
        <thead><tr><th>Protocol area</th><th>Behavior</th></tr></thead>
        <tbody>
          <tr><td>NIP-01</td><td>Standard <code>EVENT</code>, <code>REQ</code>, <code>CLOSE</code>, <code>EOSE</code>, and <code>NOTICE</code> relay flow with marketplace write admission.</td></tr>
          <tr><td>NIP-09</td><td>Author-only event deletion.</td></tr>
          <tr><td>NIP-11</td><td>Relay metadata document at the WebSocket origin.</td></tr>
          <tr><td>NIP-42</td><td>{{if .NIP42Enabled}}Enabled in <code>{{.NIP42Mode}}</code> mode. AUTH events (<code>kind: 22242</code>) must use the exact canonical relay URL <code>{{.RelayServiceURL}}</code> and are accepted only via WebSocket <code>AUTH</code> (rejected as ordinary <code>EVENT</code> writes alongside Blossom HTTP auth <code>kind: 24242</code>).{{else}}Disabled by relay configuration.{{end}}</td></tr>
          <tr><td>NIP-45</td><td>Event <code>COUNT</code> support with read-authentication and filter bounds.</td></tr>
          <tr><td>NIP-47 / NIP-46</td><td>Nostr Wallet Connect info (<code>kind: 13194</code>), ephemeral wallet requests/replies (<code>kind: 23194</code>, <code>kind: 23195</code>), and remote-signer messages (<code>kind: 24133</code>) are accepted when validly signed; ephemeral RPC kinds (<code>23194</code>, <code>23195</code>, <code>24133</code>) are never persisted to disk and require NIP-42 sender or <code>#p</code> recipient authentication for subscriptions.</td></tr>
          <tr><td>NIP-50</td><td>Search filters use the Brainstorm/cache/PostgreSQL pipeline. After NIP-42 authentication, paid users can select <code>observer:me</code> or the public key of a paid mutual follow.</td></tr>
          <tr><td>NIP-04 / NIP-17 / NIP-59</td><td>Stored and live reads of <code>kind: 1059</code> gift wraps are restricted to the NIP-42 authenticated <code>#p</code> recipient; private direct-message and order kinds (<code>4</code>, <code>13</code>, <code>14</code>, <code>15</code>, <code>16</code>, <code>17</code>) require NIP-42 sender or <code>#p</code> recipient authentication for both queries and live broadcasts.</td></tr>
          <tr><td>ContextVM</td><td>CEP-6 kinds 11316/11317 announce server and tool metadata; CEP-8 encrypted or plaintext JSON-RPC uses ephemeral kind:25910.</td></tr>
        </tbody>
      </table>
      <h3>NIP-50 search example</h3>
      <pre><code>["REQ","search-1",{"kinds":[30402],"search":"espresso","limit":10}]</code></pre>
      <h3>Authenticated inbox query shape</h3>
      <pre><code>["REQ","inbox-1",{"kinds":[1059],"#p":["recipient_64_hex_pubkey"],"limit":20}]</code></pre>
    </section>

    <section id="event-kinds">
      <h2>Accepted Nostr event kinds</h2>
      <p>ACE Relay is intentionally not a general-purpose social relay. Writes outside this allowlist are rejected, including ordinary kind:1 notes.</p>
      <table>
        <thead><tr><th>Kind</th><th>Name</th><th>Purpose / restriction</th></tr></thead>
        <tbody>{{range .AcceptedKinds}}<tr><td><code>{{.Kind}}</code></td><td>{{.Name}}</td><td>{{.Description}}</td></tr>{{end}}</tbody>
      </table>
    </section>

    <section id="limits">
      <h2>Operational limits and data-authority rules</h2>
      <ul>
        <li>REST responses are display snapshots and are not checkout authority. Buyers must re-query live kind:30402, 30406, 30410, and deletion events over WebSocket before payment.</li>
        <li>Marketplace writes are subject to signature verification, schema validation, moderation state, Brainstorm WoT minimums (with on-demand NIP-85 <code>kind: 30382</code> hydration across configured NIP-85 relays), rate limits, and effective subscription listing caps (default 21 active listings on the free tier; active paid entitlements preserve their granted cap).</li>
        <li>Filters, tag counts, event size, connection rates, event rates, search rates, and payment-invoice creation are bounded to reduce spam and denial-of-service impact. Specialized Conduit commerce tags allow up to 260 entries for <code>kind: 30406</code> <code>country</code>/<code>region</code> tags, 64 KB for <code>conduit_shipping_policy</code> JSON, and 16 KB for <code>kind: 30402</code> <code>conduit_shipping_adjustments</code>.</li>
        <li>ContextVM kind:11316 and kind:11317 writes are accepted only from the relay pubkey; kind:30382 WoT assertions are accepted only from configured trusted Brainstorm signers.</li>
        <li>L402 invoice minting is available only when the operator configures a real LNBits invoice key or NWC URI.</li>
      </ul>
    </section>
  </main>

  <footer>{{.RelayName}} · locally hosted documentation · <a href="/">relay home</a></footer>
</body>
</html>`))

func docsData(cfg *config.Config) docsPageData {
	mode := cfg.NIP42AuthMode
	if mode == "" {
		mode = "giftwrap"
	}
	httpBase := config.RelayHTTPBaseURL(cfg.RelayServiceURL)
	groups := docsCatalog(cfg)
	endpointCount := 0
	for _, group := range groups {
		endpointCount += len(group.Endpoints)
	}
	return docsPageData{
		RelayName:        cfg.RelayName,
		RelayDescription: cfg.RelayDescription,
		RelayServiceURL:  cfg.RelayServiceURL,
		HTTPBaseURL:      httpBase,
		APIBaseURL:       httpBase + "/api/v1",
		DocsURL:          httpBase + "/docs/",
		RelayPubkey:      cfg.RelayPubkey,
		NIP42Enabled:     cfg.NIP42AuthEnabled,
		NIP42Mode:        mode,
		NIP98Enabled:     cfg.NIP98AuthEnabled,
		EndpointCount:    endpointCount,
		Groups:           groups,
		AcceptedKinds:    relay.AcceptedMarketplaceKinds(),
	}
}

func NewDocsHandler(cfg *config.Config) http.Handler {
	return security.SecurityHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		switch r.URL.Path {
		case "/docs", "/docs/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=300")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
			_ = docsTemplate.Execute(w, docsData(cfg))
		case "/docs/openapi.json":
			payload, err := json.MarshalIndent(buildOpenAPIDocument(cfg), "", "  ")
			if err != nil {
				http.Error(w, "openapi generation failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=300")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
}

func buildOpenAPIDocument(cfg *config.Config) map[string]any {
	httpBase := config.RelayHTTPBaseURL(cfg.RelayServiceURL)
	paths := make(map[string]any)
	for _, group := range docsCatalog(cfg) {
		for _, endpoint := range group.Endpoints {
			apiPath := strings.TrimPrefix(endpoint.Path, "/api/v1")
			if apiPath == "" {
				apiPath = "/"
			}
			operation := map[string]any{
				"operationId": openAPIOperationID(endpoint.Method, apiPath),
				"summary":     endpoint.Summary,
				"description": endpoint.Description + "\n\nAuthentication: " + endpoint.Auth + "\nAccess: " + endpoint.Access,
				"tags":        []string{group.Title},
			}
			if len(endpoint.Params) > 0 {
				params := make([]map[string]any, 0, len(endpoint.Params))
				for _, p := range endpoint.Params {
					schemaType := p.Type
					if schemaType == "" {
						schemaType = "string"
					}
					schema := map[string]any{"type": schemaType}
					if p.Enum != nil && len(p.Enum) > 0 {
						schema["enum"] = p.Enum
					}
					params = append(params, map[string]any{
						"name":        p.Name,
						"in":          p.In,
						"required":    p.Required || p.In == "path",
						"description": p.Description,
						"schema":      schema,
					})
				}
				operation["parameters"] = params
			}
			if endpoint.RequestBody != "" {
				schema := endpoint.RequestBodySchema
				if schema == nil {
					schema = map[string]any{"type": "object"}
				}
				mediaType := map[string]any{"schema": schema}
				if endpoint.RequestBodyExample != nil {
					mediaType["example"] = endpoint.RequestBodyExample
				}
				operation["requestBody"] = map[string]any{
					"required":    !endpoint.RequestBodyOptional,
					"description": endpoint.RequestBody,
					"content": map[string]any{
						"application/json": mediaType,
					},
				}
			}
			responses := make(map[string]any)
			for _, response := range endpoint.Responses {
				responses[response.Status] = map[string]any{
					"description": response.Description,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"type": "object"},
						},
					},
				}
			}
			if len(responses) == 0 {
				responses["200"] = map[string]any{"description": "JSON response"}
			}
			operation["responses"] = responses
			if len(endpoint.SecuritySets) > 0 {
				securityRequirements := make([]map[string][]string, 0, len(endpoint.SecuritySets))
				for _, set := range endpoint.SecuritySets {
					req := make(map[string][]string, len(set))
					for _, scheme := range set {
						req[scheme] = []string{}
					}
					securityRequirements = append(securityRequirements, req)
				}
				operation["security"] = securityRequirements
			} else if len(endpoint.Security) > 0 {
				securityRequirements := make([]map[string][]string, 0, len(endpoint.Security))
				for _, scheme := range endpoint.Security {
					securityRequirements = append(securityRequirements, map[string][]string{scheme: {}})
				}
				operation["security"] = securityRequirements
			}

			pathItem, _ := paths[apiPath].(map[string]any)
			if pathItem == nil {
				pathItem = make(map[string]any)
				paths[apiPath] = pathItem
			}
			pathItem[strings.ToLower(endpoint.Method)] = operation
		}
	}

	return map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       cfg.RelayName + " API",
			"description": "Self-hosted ACE Relay REST API documentation. Feed responses are display snapshots; WebSocket Nostr events remain checkout authority.",
			"version":     "1.0.0",
		},
		"servers": []map[string]any{
			{"url": httpBase + "/api/v1", "description": "This relay deployment"},
		},
		"paths": paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"NIP98": map[string]any{
					"type":        "apiKey",
					"in":          "header",
					"name":        "Authorization",
					"description": "Nostr <base64-kind-27235> for endpoints where Authorization is not carrying an L402 token. Signed events are single-use.",
				},
				"NIP98Header": map[string]any{
					"type":        "apiKey",
					"in":          "header",
					"name":        "X-Nostr-Auth",
					"description": "Nostr <base64-kind-27235> co-existing alongside Authorization: L402 <macaroon>:<preimage>. Each HTTP request requires a fresh single-use signature.",
				},
				"L402": map[string]any{
					"type":        "apiKey",
					"in":          "header",
					"name":        "Authorization",
					"description": "L402 <macaroon>:<hex-preimage> after paying the invoice challenge.",
				},
			},
		},
		"x-relay-websocket": cfg.RelayServiceURL,
		"x-relay-docs":      httpBase + "/docs/",
	}
}
