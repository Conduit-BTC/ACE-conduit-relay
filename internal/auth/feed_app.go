package auth

import (
	"context"
	"net/http"
	"strings"
)

const feedAppKey ctxKey = "verified_feed_app"

func IsFeedApp(ctx context.Context) bool {
	ok, _ := ctx.Value(feedAppKey).(bool)
	return ok
}

// FeedAppMiddleware verifies a separate NIP-98 proof from the service backend.
// Never install its key as the shopper. The shared verifier binds the request
// URL and method and rejects replays across both credential headers.
func (v *NIP98Verifier) FeedAppMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proof := r.Header.Get("X-Conduit-App-Auth")
		path := r.URL.Path
		feedRead := r.Method == http.MethodGet && (strings.HasPrefix(path, "/api/v1/feeds/") ||
			strings.HasPrefix(path, "/api/v1/merchants/") ||
			path == "/api/v1/pro/feeds/firehose" || path == "/api/v1/pro/wot/export")
		if proof != "" && feedRead {
			signed := r.Clone(r.Context())
			signed.Header.Del("X-Nostr-Auth")
			signed.Header.Set("Authorization", proof)
			pk, err := v.VerifyRequest(signed)
			if err != nil {
				writeAuthError(w, http.StatusUnauthorized, err.Error())
				return
			}
			r.Body = signed.Body
			if v.cfg.IsFeedApp(pk) {
				r = r.WithContext(context.WithValue(r.Context(), feedAppKey, true))
			}
		}
		next.ServeHTTP(w, r)
	})
}
