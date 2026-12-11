package httpapi

import (
	_ "embed"
	"net/http"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
)

//go:embed favicon.svg
var conduitFaviconSVG []byte

//go:embed favicon.ico
var conduitFaviconICO []byte

func NewFaviconHandler() http.Handler {
	return security.SecurityHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var payload []byte
		contentType := "image/svg+xml"
		switch r.URL.Path {
		case "/favicon.svg":
			payload = conduitFaviconSVG
		case "/favicon.ico":
			payload = conduitFaviconICO
			contentType = "image/x-icon"
		default:
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(payload)
	}))
}
