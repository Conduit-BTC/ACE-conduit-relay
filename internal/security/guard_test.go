package security

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

func TestIPExtractor_BlocksUntrustedHeaderSpoofing(t *testing.T) {
	// 1. When TRUSTED_PROXY_CIDRS is empty, spoofed X-Forwarded-For / CF-Connecting-IP MUST be ignored
	extDirect := NewIPExtractor(nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/feeds/search", nil)
	req.RemoteAddr = "203.0.113.45:51234"
	req.Header.Set("X-Forwarded-For", "198.51.100.99")
	req.Header.Set("CF-Connecting-IP", "198.51.100.88")

	if got := extDirect.ClientIP(req); got != "203.0.113.45" {
		t.Fatalf("expected direct RemoteAddr 203.0.113.45, got spoofed %s", got)
	}

	// 2. When behind trusted proxy CIDR, right-most untrusted XFF hop is selected (defeating prepended spoofed XFF)
	extProxy := NewIPExtractor([]string{"10.0.0.0/8"})
	reqProxy := httptest.NewRequest(http.MethodGet, "/api/v1/feeds/search", nil)
	reqProxy.RemoteAddr = "10.1.2.3:44300"
	reqProxy.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.77, 10.1.2.9")

	if got := extProxy.ClientIP(reqProxy); got != "198.51.100.77" {
		t.Fatalf("expected right-most untrusted client IP 198.51.100.77, got %s", got)
	}
}

func TestRateLimiterAndReplayGuard(t *testing.T) {
	rl := NewRateLimiter(12, 2)
	if !rl.Allow("attacker-ip") || !rl.Allow("attacker-ip") {
		t.Fatalf("expected initial burst of 2 to pass")
	}
	if rl.Allow("attacker-ip") {
		t.Fatalf("expected 3rd immediate burst request to be rate-limited")
	}

	rg := NewReplayGuard(128)
	if !rg.ClaimOnce("event-123", time.Minute) {
		t.Fatalf("expected first claim to succeed")
	}
	if rg.ClaimOnce("event-123", time.Minute) {
		t.Fatalf("expected replay claim to fail")
	}
}

func TestCountLeadingZeroBitsAndEscapeILIKE(t *testing.T) {
	var id nostr.ID
	id[0] = 0x00
	id[1] = 0x0F // 8 + 4 = 12 leading zero bits
	if got := CountLeadingZeroBits(id); got != 12 {
		t.Fatalf("expected 12 PoW bits, got %d", got)
	}

	escaped := EscapeILIKE(`100%_off\deal`)
	if escaped != `100\%\_off\\deal` {
		t.Fatalf("unexpected ILIKE escape: %s", escaped)
	}
}
