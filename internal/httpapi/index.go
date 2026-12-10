package httpapi

import (
	"html/template"
	"net/http"

	"github.com/conduit-market/newrelay/internal/config"
	"github.com/conduit-market/newrelay/internal/relay"
	"github.com/conduit-market/newrelay/internal/security"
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
  <link rel="icon" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 64 64'%3E%3Crect width='64' height='64' rx='14' fill='%2371d6ff'/%3E%3Ctext x='32' y='42' font-family='sans-serif' font-size='31' font-weight='700' text-anchor='middle' fill='%23090d14'%3EA%3C/text%3E%3C/svg%3E">
  <style>
    :root { color-scheme: dark; --bg: #090d14; --panel: #111927; --panel2: #151f30; --text: #ecf3ff; --muted: #9fb0c7; --line: #263750; --accent: #71d6ff; --accent2: #a7f3b8; --warn: #ffd479; }
    * { box-sizing: border-box; }
    body { margin: 0; font-family: ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; background: radial-gradient(circle at 20% 0%, #13253e 0, var(--bg) 36rem); color: var(--text); line-height: 1.55; }
    a { color: var(--accent); text-decoration: none; }
    a:hover { text-decoration: underline; }
    code { color: var(--accent2); background: #0a111d; border: 1px solid var(--line); border-radius: .35rem; padding: .08rem .32rem; overflow-wrap: anywhere; }
    header, main, footer { width: min(1120px, calc(100% - 2rem)); margin: 0 auto; }
    header { padding: 4rem 0 2rem; }
    main { display: grid; gap: 1rem; padding-bottom: 3rem; }
    footer { color: var(--muted); padding: 0 0 2.5rem; font-size: .92rem; }
    h1 { margin: .25rem 0 .75rem; font-size: clamp(2.1rem, 6vw, 4.6rem); line-height: 1; letter-spacing: -.045em; }
    h2 { margin: 0 0 .8rem; font-size: 1.25rem; }
    p { margin: .4rem 0 .8rem; }
    .eyebrow { color: var(--accent); font-weight: 700; text-transform: uppercase; letter-spacing: .12em; font-size: .8rem; }
    .lede { color: var(--muted); max-width: 760px; font-size: 1.12rem; }
    .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(280px, 1fr)); gap: 1rem; }
    section, .card { background: color-mix(in srgb, var(--panel) 88%, transparent); border: 1px solid var(--line); border-radius: 1rem; padding: 1.25rem; box-shadow: 0 18px 50px rgb(0 0 0 / .18); }
    .actions { display: flex; flex-wrap: wrap; gap: .7rem; margin-top: 1.4rem; }
    .button { border: 1px solid #3b5578; background: var(--panel2); color: var(--text); border-radius: .65rem; padding: .65rem .9rem; font-weight: 650; }
    .button.primary { background: #123d58; border-color: #28749f; }
    .pill { display: inline-flex; align-items: center; border: 1px solid var(--line); border-radius: 999px; color: var(--accent2); padding: .18rem .58rem; margin: .1rem .2rem .1rem 0; background: #0b1421; font-size: .88rem; }
    dl { display: grid; grid-template-columns: max-content 1fr; gap: .55rem .9rem; margin: 0; }
    dt { color: var(--muted); font-weight: 650; }
    dd { margin: 0; overflow-wrap: anywhere; }
    ul { margin: .5rem 0 0; padding-left: 1.2rem; }
    li { margin: .48rem 0; }
    table { width: 100%; border-collapse: collapse; font-size: .93rem; }
    th, td { text-align: left; vertical-align: top; padding: .55rem .5rem; border-bottom: 1px solid var(--line); }
    th { color: var(--muted); font-size: .8rem; text-transform: uppercase; letter-spacing: .06em; }
    td:first-child { white-space: nowrap; }
    .muted { color: var(--muted); }
    .warning { color: var(--warn); }
    @media (max-width: 680px) { header { padding-top: 2.5rem; } dl { grid-template-columns: 1fr; } table { display: block; overflow-x: auto; } }
  </style>
</head>
<body>
  <header>
    <div class="eyebrow">Agentic Commerce Engine Relay</div>
    <h1>{{.RelayName}}</h1>
    <p class="lede">{{.RelayDescription}}</p>
    <div class="actions">
      <a class="button primary" href="/api/v1/health">Service health</a>
      <a class="button" href="/api/v1/payments/discovery">Payment discovery</a>
      <a class="button" href="https://github.com/Conduit-BTC/ACE-conduit-relay/blob/main/docs/API_AND_WEBSOCKET_SPEC.md">REST &amp; WebSocket specification</a>
    </div>
  </header>

  <main>
    <div class="grid">
      <section>
        <h2>Connect</h2>
        <dl>
          <dt>WebSocket</dt><dd><code>{{.RelayServiceURL}}</code></dd>
          <dt>Relay pubkey</dt><dd>{{if .RelayPubkey}}<code>{{.RelayPubkey}}</code>{{else}}<span class="muted">not configured</span>{{end}}</dd>
          <dt>NIP-11 metadata</dt><dd>request this URL with <code>Accept: application/nostr+json</code></dd>
          <dt>NIP-42 auth</dt><dd>{{if .NIP42Enabled}}<span class="pill">enabled · {{.NIP42Mode}}</span>{{else}}<span class="pill warning">disabled</span>{{end}}</dd>
          <dt>NIP-98 REST auth</dt><dd>{{if .NIP98Enabled}}<span class="pill">enabled</span>{{else}}<span class="pill warning">disabled</span>{{end}}</dd>
        </dl>
      </section>

      <section>
        <h2>Documentation</h2>
        <ul>
          {{range .Docs}}<li><a href="{{.Path}}">{{.Label}}</a><br><span class="muted">{{.Description}}</span></li>{{end}}
        </ul>
      </section>
    </div>

    <section>
      <h2>REST API quick links</h2>
      <p class="muted">Public and ruleset-gated endpoints can be opened directly. Subscriber, telemetry, payment-redemption, and mutating endpoints additionally require the NIP-98, signed-event, webhook, or L402 credentials described in the specification.</p>
      <ul>
        {{range .Endpoints}}<li><a href="{{.Path}}"><code>{{.Path}}</code></a> — {{.Description}}</li>{{end}}
      </ul>
    </section>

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
        <li>Commerce writes (<code>30402</code>, <code>30406</code>, <code>30409</code>, <code>30410</code>) are subject to moderation status, Brainstorm Web-of-Trust minimums, schema validation, and free/pro listing quotas.</li>
        <li><code>kind: 1059</code> gift wraps require a valid recipient tag and optional proof-of-work; stored or live inbox reads are restricted to the recipient authenticated with NIP-42.</li>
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
			Label:       "REST API, WebSocket, L402 & ContextVM specification",
			Path:        "https://github.com/Conduit-BTC/ACE-conduit-relay/blob/main/docs/API_AND_WEBSOCKET_SPEC.md",
			Description: "Complete endpoint reference, NIP-42/NIP-98 behavior, WebSocket policy, and payment flows",
		},
		{
			Label:       "Architecture and data flows",
			Path:        "https://github.com/Conduit-BTC/ACE-conduit-relay/blob/main/docs/ARCHITECTURE_AND_DATA_FLOWS.md",
			Description: "Client/relay separation, Brainstorm synchronization, Event Markets, and system diagrams",
		},
		{
			Label:       "Monetization and placement rules",
			Path:        "https://github.com/Conduit-BTC/ACE-conduit-relay/blob/main/docs/MONETIZATION_AND_PLACEMENT_RULES.md",
			Description: "JSON ruleset, paid feeds, field redaction, subscriber entitlement, and placement policy",
		},
		{
			Label:       "Supabase security and operations",
			Path:        "https://github.com/Conduit-BTC/ACE-conduit-relay/blob/main/docs/SUPABASE_SECURITY_AND_OPS.md",
			Description: "Schema inventory, row-level security, operational controls, and Supavisor hardening",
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

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		_ = browserIndexTemplate.Execute(w, data)
	}))
}
