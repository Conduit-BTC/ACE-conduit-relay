package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLogoHandlerServesConduitBrandMark(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/logo.svg", nil)
	rr := httptest.NewRecorder()

	NewLogoHandler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "image/svg+xml") {
		t.Fatalf("expected SVG content type, got %q", ct)
	}
	body := rr.Body.String()
	for _, want := range []string{`viewBox="0 0 386 115"`, "fill=\"#BB00FF\""} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected logo SVG to contain %q", want)
		}
	}
}

func TestLogoHandlerRejectsWrites(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/logo.svg", nil)
	rr := httptest.NewRecorder()

	NewLogoHandler().ServeHTTP(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rr.Code)
	}
}
