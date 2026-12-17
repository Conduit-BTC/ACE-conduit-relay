package httpapi

import (
	"html/template"
	"net/http"
	"net/url"
	"strings"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/relay"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
)

type indexLink struct {
	Label       string
	Path        string
	Description string
}

type indexPageData struct {
	RelayName        string
	RelayDescription string
	RelayServiceURL  string
	RelayPubkey      string
	NIP42Enabled     bool
	NIP42Mode        string
	NIP98Enabled     bool
	Endpoints        []indexLink
	Docs             []indexLink
	AcceptedKinds    []relay.MarketplaceKindInfo
}

var browserIndexTemplate = template.Must(template.New("browser-index").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.RelayName}}</title>
  <link rel="icon" href="/favicon.ico" sizes="any">
  <link rel="icon" type="image/svg+xml" href="/favicon.svg">
  <meta name="theme-color" content="#05001d">
  <style>
` + sharedPageCSS + `
  </style>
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
        <a href="/" aria-current="page">Home</a>
        <a href="/docs/">Docs</a>
        <a href="/api/v1/health">Health</a>
      </div>
    </div>
  </nav>

  <header class="hero">
    <div class="hero-copy">
      <div class="eyebrow">Agentic Commerce Engine Relay</div>
      <h1>{{.RelayName}}</h1>
      <p class="lede">{{.RelayDescription}}</p>
      <div class="actions">
        <a class="button primary" href="/docs/">API documentation</a>
        <a class="button" href="/api/v1/health">Service health</a>
        <a class="button" href="/api/v1/payments/discovery">Payment discovery</a>
      </div>
    </div>
    <aside class="hero-card" aria-labelledby="connect-title">
      <div class="hero-card-head">
        <h2 id="connect-title">Connect</h2>
        <span class="status"><span class="status-dot" aria-hidden="true"></span>Online</span>
      </div>
      <dl>
        <dt>WebSocket</dt><dd><code>{{.RelayServiceURL}}</code></dd>
        <dt>Relay pubkey</dt><dd>{{if .RelayPubkey}}<code>{{.RelayPubkey}}</code>{{else}}<span class="muted">not configured</span>{{end}}</dd>
        <dt>NIP-11</dt><dd><code>Accept: application/nostr+json</code></dd>
        <dt>Auth</dt><dd>{{if .NIP42Enabled}}<span class="pill">NIP-42 · {{.NIP42Mode}}</span>{{else}}<span class="pill warning">NIP-42 disabled</span>{{end}}{{if .NIP98Enabled}}<span class="pill">NIP-98 REST</span>{{else}}<span class="pill warning">NIP-98 disabled</span>{{end}}</dd>
      </dl>
      <pre class="snippet"><code>nak req -k 30402 -l 5 {{.RelayServiceURL}}</code></pre>
    </aside>
  </header>

  <main>
    <div class="grid">
      <section>
        <h2>Documentation</h2>
        <ul>
          {{range .Docs}}<li><a href="{{.Path}}">{{.Label}}</a><br><span class="muted">{{.Description}}</span></li>{{end}}
        </ul>
      </section>

      <section>
        <h2>REST API quick links</h2>
        <p class="muted">Public and ruleset-gated endpoints can be opened directly. Subscriber, telemetry, payment-redemption, and mutating endpoints additionally require the NIP-98, signed-event, or L402 credentials described in the <a href="/docs/#authentication">local API documentation</a>.</p>
        <ul>
          {{range .Endpoints}}<li><a href="{{.Path}}"><code>{{.Path}}</code></a> — {{.Description}}</li>{{end}}
        </ul>
      </section>
    </div>

    <section>
      <h2>Accepted Nostr event kinds</h2>
      <p>ACE Relay is a commerce relay, not a general-purpose social relay. Writes outside this allowlist are rejected; for example, ordinary <code>kind: 1</code> social notes are not accepted.</p>
      <table>
        <thead><tr><th>Kind</th><th>Name</th><th>Purpose / restriction</th></tr></thead>
        <tbody>{{range .AcceptedKinds}}<tr><td><code>{{.Kind}}</code></td><td>{{.Name}}</td><td>{{.Description}}</td></tr>{{end}}</tbody>
      </table>
    </section>

    <section>
      <h2>Relay limitations and admission policy</h2>
      <ul>
        <li>Commerce writes (<code>30402</code>, <code>30406</code>, <code>30409</code>, <code>30410</code>) are subject to signature verification, moderation status, Brainstorm Web-of-Trust minimums (with on-demand NIP-85 <code>kind: 30382</code> hydration), schema validation, and free/paid listing quotas (default 21 active listings on the free tier).</li>
        <li><code>kind: 1059</code> gift wraps require a valid recipient tag and optional proof-of-work; stored or live inbox reads are restricted to the <code>#p</code> recipient authenticated with NIP-42. Private direct-message, order, wallet, and signer kinds (<code>4</code>, <code>13</code>–<code>17</code>, <code>23194</code>, <code>23195</code>, <code>24133</code>) also require NIP-42 sender or <code>#p</code> recipient authentication for queries and live broadcasts.</li>
        <li><code>kind: 22242</code> (NIP-42 relay auth) and <code>kind: 24242</code> (Blossom HTTP auth) are authentication credentials and are rejected when submitted as ordinary <code>EVENT</code> writes.</li>
        <li><code>kind: 30382</code> Web-of-Trust assertions are accepted only from configured trusted Brainstorm signers.</li>
        <li><code>kind: 11316</code> and <code>kind: 11317</code> ContextVM announcements are accepted only from the relay pubkey.</li>
        <li>NIP-42 enforcement is configurable as <code>giftwrap</code>, <code>writes</code>, or <code>all</code>; the active mode is shown above.</li>
        <li>Filters, tags, content sizes, connection rates, event rates, and gift-wrap rates are bounded to reduce spam and denial-of-service impact.</li>
      </ul>
    </section>
  </main>

  <footer>ACE Relay · Nostr marketplace, Event Markets, Brainstorm WoT ranking, L402 Lightning monetization, and ContextVM agent commerce.</footer>
</body>
</html>`))

func NewBrowserIndexHandler(cfg *config.Config) http.Handler {
	endpoints := []indexLink{
		{Path: "/api/v1/health", Description: "Supabase, Lightning, authentication, ContextVM, and Brainstorm health"},
		{Path: "/api/v1/feeds/favorites", Description: "Weighted featured products, merchants, and events"},
		{Path: "/api/v1/feeds/search?scope=all&q=coffee", Description: "Scoped marketplace search with Brainstorm/cache/PostgreSQL fallback"},
		{Path: "/api/v1/feeds/categories", Description: "Predefined category feed index"},
		{Path: "/api/v1/feeds/events", Description: "Event-market discovery feed"},
		{Path: "/api/v1/payments/discovery", Description: "L402 pricing, subscriber tiers, and ContextVM tool discovery"},
		{Path: "/api/v1/payments/ruleset", Description: "Active monetization, delivery, redaction, and placement ruleset"},
	}
	docs := []indexLink{
		{
			Label:       "REST API reference",
			Path:        "/docs/",
			Description: "Swagger-style endpoint catalog with parameters, response behavior, authentication, and examples",
		},
		{
			Label:       "Machine-readable OpenAPI document",
			Path:        "/docs/openapi.json",
			Description: "OpenAPI 3.0 JSON generated from the same endpoint catalog for client tooling",
		},
		{
			Label:       "WebSocket protocol and accepted kinds",
			Path:        "/docs/#websocket",
			Description: "NIP-42/NIP-50/NIP-59 behavior, ContextVM transport, and the commerce-only kind allowlist",
		},
		{
			Label:       "Authentication and payment proofs",
			Path:        "/docs/#authentication",
			Description: "NIP-98 HTTP signatures, L402 Lightning challenges, and single-use replay protection",
		},
	}

	return security.SecurityHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		mode := cfg.NIP42AuthMode
		if mode == "" {
			mode = "giftwrap"
		}
		data := indexPageData{
			RelayName:        cfg.RelayName,
			RelayDescription: cfg.RelayDescription,
			RelayServiceURL:  cfg.RelayServiceURL,
			RelayPubkey:      cfg.RelayPubkey,
			NIP42Enabled:     cfg.NIP42AuthEnabled,
			NIP42Mode:        mode,
			NIP98Enabled:     cfg.NIP98AuthEnabled,
			Endpoints:        endpoints,
			Docs:             docs,
			AcceptedKinds:    relay.AcceptedMarketplaceKinds(),
		}

		addVaryHeader(w.Header(), "Accept")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		_ = browserIndexTemplate.Execute(w, data)
	}))
}

// WithAcceptVaryMiddleware adds `Vary: Accept` on non-WebSocket HTTP requests to the relay root
// (and any configured `RelayServiceURL` path) so shared HTTP caches never serve cached browser HTML
// in place of Khatru's `Accept: application/nostr+json` NIP-11 metadata response (or vice versa).
func WithAcceptVaryMiddleware(cfg *config.Config, next http.Handler) http.Handler {
	wsPath := "/"
	if cfg != nil && strings.TrimSpace(cfg.RelayServiceURL) != "" {
		if parsed, err := url.Parse(strings.TrimSpace(cfg.RelayServiceURL)); err == nil && parsed.Path != "" {
			wsPath = strings.TrimSuffix(parsed.Path, "/")
			if wsPath == "" {
				wsPath = "/"
			}
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqPath := strings.TrimSuffix(r.URL.Path, "/")
		if reqPath == "" {
			reqPath = "/"
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && (reqPath == "/" || reqPath == wsPath) {
			addVaryHeader(w.Header(), "Accept")
		}
		next.ServeHTTP(w, r)
	})
}

func addVaryHeader(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}
