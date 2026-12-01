package main

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// limiter is a per-client token bucket: each client may spend up to burst tokens at once, and
// tokens refill at one per `every`. Buckets that have refilled completely carry no information and
// are dropped, so memory stays proportional to recently active clients.
type limiter struct {
	burst float64
	every time.Duration

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(burst int, every time.Duration) *limiter {
	l := &limiter{burst: float64(burst), every: every, buckets: map[string]*bucket{}}
	go func() {
		for range time.Tick(10 * time.Minute) {
			l.prune()
		}
	}()
	return l
}

// refill brings key's bucket up to date and returns it (nil when the client has a full bucket).
// Caller holds l.mu.
func (l *limiter) refill(key string, now time.Time) *bucket {
	b := l.buckets[key]
	if b == nil {
		return nil
	}
	b.tokens = min(l.burst, b.tokens+float64(now.Sub(b.last))/float64(l.every))
	b.last = now
	return b
}

// take spends one of key's tokens, reporting false (and spending nothing) if none are left.
func (l *limiter) take(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b := l.refill(key, now)
	if b == nil {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// refund gives back a token taken for a request that turned out not to count.
func (l *limiter) refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b := l.refill(key, time.Now()); b != nil {
		b.tokens = min(l.burst, b.tokens+1)
	}
}

func (l *limiter) prune() {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for key := range l.buckets {
		if l.refill(key, now).tokens >= l.burst {
			delete(l.buckets, key)
		}
	}
}

// rateLimit guards the endpoints worth abusing. Passwords are hashed with deliberately slow
// PBKDF2, so a token is taken before the handler runs (atomically, so parallel requests can't
// all slip past) and a flood is turned away without costing any hashing. Registration keeps the
// token for every attempt; login refunds it on success, so players who type their password
// correctly are never limited.
type rateLimit struct {
	limiter *limiter
	failed  func(body string) bool // nil: every attempt counts
	tooMany string                 // reply while limited
}

var rateLimits = map[string]rateLimit{
	"Accounts/registerWithNickname": {
		limiter: newLimiter(5, 12*time.Minute), // 5 at once, then 5 an hour
		tooMany: elementText("RegisterError", "TooManyAttempts"),
	},
	"Accounts/login": {
		limiter: newLimiter(10, time.Minute), // 10 wrong passwords at once, then 1 a minute
		failed:  func(body string) bool { return strings.HasPrefix(body, "<LoginError") },
		tooMany: element("LoginError"),
	},
}

// clientKey identifies a client for rate limiting: its IPv4 address, or its IPv6 /64 (one
// customer's allocation, so hopping addresses inside it doesn't reset the limit).
func (s *Server) clientKey(r *http.Request) string {
	addr := s.clientAddr(r)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}
	ip := net.ParseIP(addr)
	if ip == nil {
		return addr
	}
	if ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip.String()
}
