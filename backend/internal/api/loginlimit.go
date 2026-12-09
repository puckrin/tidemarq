package api

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// loginLimiter throttles /auth/login by remote IP. A simple sliding window
// that keeps a short list of recent timestamps per IP. The floor (5 attempts
// per minute) is generous enough that typo-fat-finger-retry still works and
// tight enough that a password-spray against a known username costs an hour
// per hundred guesses rather than seconds.
//
// Not DoS-proof: a single IP can only run up its own bucket. The point here
// is to slow credential-stuffing of the known admin username at install time,
// since the admin password is operator-chosen and may not be strong.
type loginLimiter struct {
	mu        sync.Mutex
	hits      map[string][]time.Time
	window    time.Duration
	maxInWin  int
	lastSweep time.Time
}

// defaultLoginRateWindow and defaultLoginRateMax are the floor used when the
// caller passes zero/zero. Keep them close to the sensible production setting
// so forgotten wiring doesn't silently disable the limiter.
const (
	defaultLoginRateWindow = time.Minute
	defaultLoginRateMax    = 5
)

func newLoginLimiter(maxInWin int, window time.Duration) *loginLimiter {
	if maxInWin <= 0 {
		maxInWin = defaultLoginRateMax
	}
	if window <= 0 {
		window = defaultLoginRateWindow
	}
	return &loginLimiter{
		hits:      make(map[string][]time.Time),
		window:    window,
		maxInWin:  maxInWin,
		lastSweep: time.Now(),
	}
}

// allow returns (ok, retryAfter). When ok is false, retryAfter is the delay
// before the next attempt from that IP is likely to succeed.
func (l *loginLimiter) allow(ip string) (bool, time.Duration) {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	// Opportunistic sweep: once a minute, drop empty buckets so a wide spray
	// does not grow the map without bound.
	if now.Sub(l.lastSweep) > time.Minute {
		for k, ts := range l.hits {
			kept := ts[:0]
			for _, t := range ts {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(l.hits, k)
			} else {
				l.hits[k] = kept
			}
		}
		l.lastSweep = now
	}

	ts := l.hits[ip]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.maxInWin {
		retry := l.window - now.Sub(kept[0])
		if retry < time.Second {
			retry = time.Second
		}
		l.hits[ip] = kept
		return false, retry
	}
	kept = append(kept, now)
	l.hits[ip] = kept
	return true, 0
}

// clientIP returns r.RemoteAddr with the port stripped. middleware.RealIP has
// already rewritten RemoteAddr from X-Forwarded-For/X-Real-IP where present.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
