package server

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const maxRateLimitEntries = 4096

// rateLimiter enforces a fixed-window per-client-IP request cap on sensitive Admin auth endpoints.
type rateLimiter struct {
	limit  int
	window time.Duration
	now    func() time.Time

	mu      sync.Mutex
	buckets map[string]rateBucket
}

type rateBucket struct {
	count   int
	resetAt time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		limit:   limit,
		window:  window,
		now:     time.Now,
		buckets: make(map[string]rateBucket),
	}
}

func (rl *rateLimiter) allow(key string) bool {
	now := rl.now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if len(rl.buckets) >= maxRateLimitEntries {
		for k, b := range rl.buckets {
			if !now.Before(b.resetAt) {
				delete(rl.buckets, k)
			}
		}
		if len(rl.buckets) >= maxRateLimitEntries {
			clear(rl.buckets)
		}
	}

	b, ok := rl.buckets[key]
	if !ok || !now.Before(b.resetAt) {
		rl.buckets[key] = rateBucket{count: 1, resetAt: now.Add(rl.window)}
		return true
	}
	if b.count >= rl.limit {
		return false
	}
	b.count++
	rl.buckets[key] = b
	return true
}

// clientIP extracts the client IP for rate limiting. Only when r.RemoteAddr matches a
// trusted proxy does it inspect X-Forwarded-For, walking right-to-left to skip trusted hops
// and prevent leftmost-value spoofing.
func clientIP(r *http.Request, isTrustedProxy func(addr string) bool) string {
	remoteHost := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		remoteHost = host
	}
	if isTrustedProxy != nil && isTrustedProxy(r.RemoteAddr) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			var fallback string
			for i := len(parts) - 1; i >= 0; i-- {
				candidate := strings.TrimSpace(parts[i])
				if candidate == "" {
					continue
				}
				ip, err := netip.ParseAddr(candidate)
				if err != nil {
					continue
				}
				canonical := ip.Unmap().String()
				if fallback == "" {
					fallback = canonical
				}
				if !isTrustedProxy(canonical) {
					return canonical
				}
			}
			if fallback != "" {
				return fallback
			}
		}
	}
	if remoteHost != "" {
		return remoteHost
	}
	return "unknown"
}
