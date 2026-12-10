package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFaviconHandlerServesPurpleConduitIcon(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)
	rr := httptest.NewRecorder()

	NewFaviconHandler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "image/svg+xml") {
		t.Fatalf("expected SVG content type, got %q", ct)
	}
	if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=86400") {
		t.Fatalf("expected favicon cache header, got %q", cc)
	}
	body := rr.Body.String()
	for _, want := range []string{`viewBox="0 0 78 115"`, "fill:#BB00FF"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected favicon SVG to contain %q", want)
		}
	}
	if strings.Contains(body, "fill:white") {
		t.Fatalf("favicon SVG must not retain the white source fill")
	}
}

func TestFaviconHandlerServesICOFallback(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	rr := httptest.NewRecorder()

	NewFaviconHandler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "image/x-icon") {
		t.Fatalf("expected ICO content type, got %q", ct)
	}
	if !bytes.HasPrefix(rr.Body.Bytes(), []byte{0x00, 0x00, 0x01, 0x00}) {
		t.Fatalf("expected ICO magic bytes")
	}
}

func TestFaviconHandlerRejectsWrites(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/favicon.svg", nil)
	rr := httptest.NewRecorder()

	NewFaviconHandler().ServeHTTP(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rr.Code)
	}
}
