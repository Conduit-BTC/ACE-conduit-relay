package httpapi

import (
	_ "embed"
	"net/http"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/security"
)

//go:embed logo.svg
var conduitLogoSVG []byte

func NewLogoHandler() http.Handler {
	return security.SecurityHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(conduitLogoSVG)
	}))
}
