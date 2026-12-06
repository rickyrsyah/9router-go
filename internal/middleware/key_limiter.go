package middleware

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// keyBucket tracks per-key request timestamps for sliding-window RPM and
// UTC-day RPD/token enforcement.
type keyBucket struct {
	minuteHits []time.Time
	dayKey     string
	dayCount   int
	dayTokens  int
}

// KeyRateLimiter enforces optional per-key RPM (requests per minute) and
// RPD (requests per UTC day) limits in memory.
type KeyRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*keyBucket
}

// NewKeyRateLimiter creates a new per-key rate limiter.
func NewKeyRateLimiter() *KeyRateLimiter {
	return &KeyRateLimiter{
		buckets: make(map[string]*keyBucket),
	}
}

// Allow checks whether keyID may issue another request at now under maxRpm,
// maxRpd and maxTokensPerDay (<= 0 disables the respective limit). When
// rejected, it returns allowed=false, a human-readable reason, and a
// Retry-After duration in seconds.
func (l *KeyRateLimiter) Allow(keyID string, maxRpm, maxRpd, maxTokensPerDay int, now time.Time) (allowed bool, reason string, retryAfterSec int) {
	return l.AllowSubject(keyID, maxRpm, maxRpd, maxTokensPerDay, now, "API key")
}

// AllowSubject is Allow with a caller-supplied label in the rejection reason.
// All three limits <= 0 means unlimited: no bucket is created and no request
// timestamp is recorded.
func (l *KeyRateLimiter) AllowSubject(keyID string, maxRpm, maxRpd, maxTokensPerDay int, now time.Time, subject string) (allowed bool, reason string, retryAfterSec int) {
	if maxRpm <= 0 && maxRpd <= 0 && maxTokensPerDay <= 0 {
		return true, "", 0
	}
	if subject == "" {
		subject = "Request"
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[keyID]
	if !ok {
		b = &keyBucket{}
		l.buckets[keyID] = b
	}

	// Prune timestamps older than 60s.
	cutoff := now.Add(-time.Minute)
	if len(b.minuteHits) > 0 {
		keep := 0
		for _, ts := range b.minuteHits {
			if ts.After(cutoff) {
				b.minuteHits[keep] = ts
				keep++
			}
		}
		b.minuteHits = b.minuteHits[:keep]
	}

	// Reset daily counter on UTC day rollover.
	today := now.UTC().Format("2006-01-02")
	if b.dayKey != today {
		b.dayKey = today
		b.dayCount = 0
		b.dayTokens = 0
	}

	if maxRpm > 0 && len(b.minuteHits) >= maxRpm {
		oldest := b.minuteHits[0]
		wait := int(time.Until(oldest.Add(time.Minute)).Seconds())
		if wait < 1 {
			wait = int(oldest.Add(time.Minute).Sub(now).Seconds())
		}
		if wait < 1 {
			wait = 1
		}
		return false, fmt.Sprintf("%s rate limit exceeded (requests per minute).", subject), wait
	}

	if maxRpd > 0 && b.dayCount >= maxRpd {
		nextDay := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day()+1, 0, 0, 0, 0, time.UTC)
		wait := int(nextDay.Sub(now.UTC()).Seconds())
		if wait < 1 {
			wait = 1
		}
		return false, fmt.Sprintf("%s daily request limit exceeded.", subject), wait
	}

	if maxTokensPerDay > 0 && b.dayTokens >= maxTokensPerDay {
		nextDay := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day()+1, 0, 0, 0, 0, time.UTC)
		wait := int(nextDay.Sub(now.UTC()).Seconds())
		if wait < 1 {
			wait = 1
		}
		return false, fmt.Sprintf("%s daily token limit exceeded.", subject), wait
	}

	if maxRpm > 0 {
		b.minuteHits = append(b.minuteHits, now)
	}
	if maxRpd > 0 {
		b.dayCount++
	}
	return true, "", 0
}

// ChargeTokens records completed token usage for keyID. A nil or non-positive
// count is ignored. The counter shares the UTC-day rollover with RPD.
func (l *KeyRateLimiter) ChargeTokens(keyID string, tokens int, now time.Time) {
	if keyID == "" || tokens <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[keyID]
	if !ok {
		b = &keyBucket{}
		l.buckets[keyID] = b
	}
	today := now.UTC().Format("2006-01-02")
	if b.dayKey != today {
		b.dayKey = today
		b.dayCount = 0
		b.dayTokens = 0
	}
	b.dayTokens += tokens
}

type tokenChargeSinkKey struct{}

type tokenChargeSink struct {
	limiter *KeyRateLimiter
	keyID   string
}

// WithTokenChargeSink attaches the limiter and key ID that downstream handlers
// charge once the request's usage is known.
func (l *KeyRateLimiter) WithTokenChargeSink(ctx context.Context, keyID string) context.Context {
	if l == nil || keyID == "" {
		return ctx
	}
	return context.WithValue(ctx, tokenChargeSinkKey{}, &tokenChargeSink{limiter: l, keyID: keyID})
}

// ChargeTokens charges the request context's sink, if one is attached.
func ChargeTokens(ctx context.Context, tokens int) {
	if ctx == nil || tokens <= 0 {
		return
	}
	sink, ok := ctx.Value(tokenChargeSinkKey{}).(*tokenChargeSink)
	if !ok || sink == nil || sink.limiter == nil {
		return
	}
	sink.limiter.ChargeTokens(sink.keyID, tokens, time.Now())
}
