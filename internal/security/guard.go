package security

import (
	"encoding/json"
	"math/bits"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
)

// IPExtractor prevents X-Forwarded-For / CF-Connecting-IP spoofing by only trusting
// forwarded headers when the TCP peer IP belongs to an explicitly configured proxy CIDR.
type IPExtractor struct {
	trustedNets []*net.IPNet
}

func NewIPExtractor(cidrs []string) *IPExtractor {
	var nets []*net.IPNet
	for _, raw := range cidrs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "/") {
			if ip := net.ParseIP(raw); ip != nil {
				if ip.To4() != nil {
					raw += "/32"
				} else {
					raw += "/128"
				}
			}
		}
		if _, n, err := net.ParseCIDR(raw); err == nil {
			nets = append(nets, n)
		}
	}
	return &IPExtractor{trustedNets: nets}
}

func (e *IPExtractor) ClientIP(r *http.Request) string {
	remoteHost := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		remoteHost = host
	}
	remoteIP := net.ParseIP(strings.TrimSpace(remoteHost))

	if e != nil && len(e.trustedNets) > 0 && remoteIP != nil && e.isTrusted(remoteIP) {
		if cfIP := net.ParseIP(strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))); cfIP != nil {
			return cfIP.String()
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			// Walk right-to-left to pick the right-most untrusted hop (prevents client prepending spoofed XFF)
			for i := len(parts) - 1; i >= 0; i-- {
				candidate := net.ParseIP(strings.TrimSpace(parts[i]))
				if candidate != nil && !e.isTrusted(candidate) {
					return candidate.String()
				}
			}
		}
		if xrip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); xrip != nil {
			return xrip.String()
		}
	}

	if remoteIP != nil {
		return remoteIP.String()
	}
	return remoteHost
}

func (e *IPExtractor) isTrusted(ip net.IP) bool {
	for _, n := range e.trustedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

type bucket struct {
	tokens   float64
	lastSeen time.Time
}

// RateLimiter implements a memory-bounded per-key token bucket rate limiter.
type RateLimiter struct {
	mu         sync.Mutex
	ratePerSec float64
	burst      float64
	maxEntries int
	buckets    map[string]*bucket
	lastSweep  time.Time
}

func NewRateLimiter(perMinute int, burst int) *RateLimiter {
	if perMinute <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = max(2, perMinute/4)
	}
	return &RateLimiter{
		ratePerSec: float64(perMinute) / 60.0,
		burst:      float64(burst),
		maxEntries: 16384,
		buckets:    make(map[string]*bucket),
		lastSweep:  time.Now(),
	}
}

func (rl *RateLimiter) Allow(key string) bool {
	if rl == nil || key == "" {
		return true
	}
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if now.Sub(rl.lastSweep) > 2*time.Minute || len(rl.buckets) >= rl.maxEntries {
		cutoff := now.Add(-5 * time.Minute)
		for k, b := range rl.buckets {
			if b.lastSeen.Before(cutoff) {
				delete(rl.buckets, k)
			}
		}
		// Hard cap eviction under volumetric spoofed-key flood
		if len(rl.buckets) >= rl.maxEntries {
			for k := range rl.buckets {
				delete(rl.buckets, k)
				if len(rl.buckets) < rl.maxEntries/2 {
					break
				}
			}
		}
		rl.lastSweep = now
	}

	b, exists := rl.buckets[key]
	if !exists {
		rl.buckets[key] = &bucket{tokens: rl.burst - 1, lastSeen: now}
		return true
	}

	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * rl.ratePerSec
		if b.tokens > rl.burst {
			b.tokens = rl.burst
		}
	}
	b.lastSeen = now

	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}

func (rl *RateLimiter) Middleware(ipExt *IPExtractor) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if rl == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := ipExt.ClientIP(r)
			if !rl.Allow(ip) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error": "rate limit exceeded; slow down requests",
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ReplayGuard enforces single-use token / event ID anti-replay within a bounded TTL window.
type ReplayGuard struct {
	mu         sync.Mutex
	maxEntries int
	seen       map[string]time.Time
	lastSweep  time.Time
}

func NewReplayGuard(maxEntries int) *ReplayGuard {
	if maxEntries <= 0 {
		maxEntries = 32768
	}
	return &ReplayGuard{
		maxEntries: maxEntries,
		seen:       make(map[string]time.Time),
		lastSweep:  time.Now(),
	}
}

// ClaimOnce atomically records `key` until `now + ttl`. Returns false if `key` was already claimed and unexpired.
func (rg *ReplayGuard) ClaimOnce(key string, ttl time.Duration) bool {
	if rg == nil || key == "" {
		return true
	}
	now := time.Now()
	rg.mu.Lock()
	defer rg.mu.Unlock()

	if now.Sub(rg.lastSweep) > time.Minute || len(rg.seen) >= rg.maxEntries {
		for k, exp := range rg.seen {
			if now.After(exp) {
				delete(rg.seen, k)
			}
		}
		if len(rg.seen) >= rg.maxEntries {
			// Refuse new claims rather than evicting unexpired anti-replay entries!
			return false
		}
		rg.lastSweep = now
	}

	if exp, exists := rg.seen[key]; exists && now.Before(exp) {
		return false
	}
	rg.seen[key] = now.Add(ttl)
	return true
}

// CountLeadingZeroBits computes NIP-13 Proof-of-Work leading zero bits on a 32-byte Nostr event ID.
func CountLeadingZeroBits(id nostr.ID) int {
	total := 0
	for _, b := range id {
		if b == 0 {
			total += 8
			continue
		}
		total += bits.LeadingZeros8(b)
		break
	}
	return total
}

// SanitizeSearchQuery bounds query length and strips NUL/control bytes to prevent FTS CPU bombs.
func SanitizeSearchQuery(q string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 256
	}
	q = strings.TrimSpace(q)
	var b strings.Builder
	count := 0
	for _, r := range q {
		if r < 32 && r != '\t' && r != ' ' {
			continue
		}
		b.WriteRune(r)
		count++
		if count >= maxLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// EscapeILIKE escapes SQL LIKE/ILIKE metacharacters ('\', '%', '_') so user input cannot trigger wildcard amplification.
func EscapeILIKE(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// SecurityHeadersMiddleware applies strict defensive HTTP headers across all REST endpoints.
func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")

		if strings.HasPrefix(r.URL.Path, "/api/v1/payments") ||
			strings.HasPrefix(r.URL.Path, "/api/v1/subscriptions") ||
			strings.HasPrefix(r.URL.Path, "/api/v1/merchant/") ||
			strings.HasPrefix(r.URL.Path, "/api/v1/pro/") ||
			strings.HasPrefix(r.URL.Path, "/api/v1/webhooks/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
