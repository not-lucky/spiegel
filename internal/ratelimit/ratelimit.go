// Package ratelimit implements dual-bucket (per-IP + global) failed-auth rate limiting
// with rightmost untrusted X-Forwarded-For extraction and exponential backoff.
package ratelimit

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	perIPConsecThreshold = 5
	perIPWindowLimit     = 10
	globalWindowLimit    = 60
	windowDuration       = time.Minute
	maxBackoff           = 60 * time.Second
)

type ipBucket struct {
	failures    []time.Time
	consecutive int
	blockedTill time.Time
	lastSeen    time.Time
}

// Limiter tracks failed authentication attempts per client IP and globally.
type Limiter struct {
	mu           sync.Mutex
	ips          map[string]*ipBucket
	globalFails  []time.Time
	lastSweep    time.Time
}

// New creates a new dual-bucket auth rate limiter.
func New() *Limiter {
	return &Limiter{
		ips:       make(map[string]*ipBucket),
		lastSweep: time.Now(),
	}
}

// ClientIP extracts the rightmost untrusted IP from X-Forwarded-For (appended by Tailscale Funnel),
// falling back to RemoteAddr.
func ClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			if ip := strings.TrimSpace(parts[i]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Check returns (allowed, retryAfterSeconds). Must be called before token verification.
func (l *Limiter) Check(ip string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	l.pruneGlobalLocked(now)
	if len(l.globalFails) >= globalWindowLimit {
		retry := max(int(time.Until(l.globalFails[0].Add(windowDuration)).Seconds())+1, 1)
		return false, retry
	}

	b, ok := l.ips[ip]
	if !ok {
		return true, 0
	}
	if now.Before(b.blockedTill) {
		retry := max(int(b.blockedTill.Sub(now).Seconds())+1, 1)
		return false, retry
	}
	pruneSlice(&b.failures, now)
	if len(b.failures) >= perIPWindowLimit {
		retry := max(int(b.failures[0].Add(windowDuration).Sub(now).Seconds())+1, 1)
		return false, retry
	}
	return true, 0
}

// RecordFailure records an authentication failure for ip and returns the new failure count.
func (l *Limiter) RecordFailure(ip string) int {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	l.pruneGlobalLocked(now)
	l.globalFails = append(l.globalFails, now)

	b, ok := l.ips[ip]
	if !ok {
		if len(l.ips) > 4096 || now.Sub(l.lastSweep) > 2*time.Minute {
			l.sweepLocked(now)
		}
		b = &ipBucket{}
		l.ips[ip] = b
	}
	pruneSlice(&b.failures, now)
	b.failures = append(b.failures, now)
	b.consecutive++
	b.lastSeen = now

	if b.consecutive >= perIPConsecThreshold {
		shift := min(b.consecutive-perIPConsecThreshold, 5)
		backoff := min((2*time.Second)<<shift, maxBackoff)
		b.blockedTill = now.Add(backoff)
	}
	return b.consecutive
}

// RecordSuccess resets the consecutive failure counter for ip.
func (l *Limiter) RecordSuccess(ip string) {
	l.mu.Lock()
	if b, ok := l.ips[ip]; ok {
		b.consecutive = 0
		b.blockedTill = time.Time{}
	}
	l.mu.Unlock()
}

func (l *Limiter) pruneGlobalLocked(now time.Time) {
	pruneSlice(&l.globalFails, now)
}

func (l *Limiter) sweepLocked(now time.Time) {
	l.lastSweep = now
	for k, b := range l.ips {
		if now.Sub(b.lastSeen) > 5*time.Minute {
			delete(l.ips, k)
		}
	}
}

func pruneSlice(s *[]time.Time, now time.Time) {
	cutoff := now.Add(-windowDuration)
	arr := *s
	i := 0
	for i < len(arr) && arr[i].Before(cutoff) {
		i++
	}
	if i > 0 {
		*s = append(arr[:0], arr[i:]...)
	}
}
