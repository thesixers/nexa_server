package httpapi

import (
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type bucket struct {
	tokens   float64
	lastRef  time.Time
	lastSeen time.Time
}

// RateLimiter is a pure-stdlib per-key token-bucket limiter with periodic stale eviction.
type RateLimiter struct {
	rate      float64 // tokens added per second
	burst     float64
	staleTTL  time.Duration
	maxKeys   int
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

func NewRateLimiter(perMinute int, burst int) *RateLimiter {
	if perMinute <= 0 {
		perMinute = 60
	}
	if burst <= 0 {
		burst = perMinute
	}
	return &RateLimiter{
		rate:     float64(perMinute) / 60.0,
		burst:    float64(burst),
		staleTTL: 5 * time.Minute,
		maxKeys:  50_000,
		buckets:  make(map[string]*bucket),
	}
}

// Allow reports whether key may proceed at time now. If denied, retryAfterSec >= 1.
func (l *RateLimiter) Allow(key string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= time.Minute || len(l.buckets) >= l.maxKeys {
		l.sweepLocked(now)
	}

	b, ok := l.buckets[key]
	if !ok {
		l.buckets[key] = &bucket{
			tokens:   l.burst - 1.0,
			lastRef:  now,
			lastSeen: now,
		}
		return true, 0
	}

	elapsed := now.Sub(b.lastRef).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(l.burst, b.tokens+elapsed*l.rate)
		b.lastRef = now
	}
	b.lastSeen = now

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}

	deficit := 1.0 - b.tokens
	retry := int(math.Ceil(deficit / l.rate))
	if retry < 1 {
		retry = 1
	}
	return false, retry
}

func (l *RateLimiter) sweepLocked(now time.Time) {
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.lastSeen) >= l.staleTTL {
			delete(l.buckets, k)
		}
	}
	if len(l.buckets) >= l.maxKeys {
		// Hard cap fallback: shed map cleanly rather than growing unbounded under spoofed flood.
		clear(l.buckets)
	}
}

func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if ip := strings.TrimSpace(first); ip != "" {
				return ip
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if addr := strings.TrimSpace(r.RemoteAddr); addr != "" {
		return addr
	}
	return "unknown"
}
