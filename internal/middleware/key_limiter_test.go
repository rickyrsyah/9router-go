package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/models"
)

func TestAPIKeyIsExpired(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute).Format(time.RFC3339)
	future := now.Add(time.Hour).Format(time.RFC3339)

	if (&models.APIKey{}).IsExpired(now) {
		t.Fatal("key without ExpiresAt must not be expired")
	}
	if !(&models.APIKey{ExpiresAt: &past}).IsExpired(now) {
		t.Fatal("key with past ExpiresAt must be expired")
	}
	if (&models.APIKey{ExpiresAt: &future}).IsExpired(now) {
		t.Fatal("key with future ExpiresAt must not be expired")
	}
}

func TestKeyRateLimiterRPMAndRPD(t *testing.T) {
	lim := NewKeyRateLimiter()
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	// RPM = 2
	if ok, _, _ := lim.Allow("k1", 2, 0, 0, t0); !ok {
		t.Fatal("1st request should be allowed")
	}
	if ok, _, _ := lim.Allow("k1", 2, 0, 0, t0.Add(10*time.Second)); !ok {
		t.Fatal("2nd request should be allowed")
	}
	if ok, _, retry := lim.Allow("k1", 2, 0, 0, t0.Add(20*time.Second)); ok || retry < 1 {
		t.Fatalf("3rd request within 1m should be rejected with retry>=1, got ok=%v retry=%d", ok, retry)
	}
	// After 61s, window slides and allows again.
	if ok, _, _ := lim.Allow("k1", 2, 0, 0, t0.Add(61*time.Second)); !ok {
		t.Fatal("request after 61s should be allowed")
	}

	// RPD = 2
	if ok, _, _ := lim.Allow("k2", 0, 2, 0, t0); !ok {
		t.Fatal("1st daily request should be allowed")
	}
	if ok, _, _ := lim.Allow("k2", 0, 2, 0, t0.Add(2*time.Minute)); !ok {
		t.Fatal("2nd daily request should be allowed")
	}
	if ok, _, retry := lim.Allow("k2", 0, 2, 0, t0.Add(5*time.Minute)); ok || retry < 1 {
		t.Fatalf("3rd daily request should be rejected, got ok=%v retry=%d", ok, retry)
	}
	// Next UTC day resets counter.
	if ok, _, _ := lim.Allow("k2", 0, 2, 0, t0.Add(24*time.Hour)); !ok {
		t.Fatal("request on next UTC day should be allowed")
	}
}

func TestKeyRateLimiterDailyTokensAndSink(t *testing.T) {
	lim := NewKeyRateLimiter()
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	if ok, _, _ := lim.Allow("k3", 0, 0, 100, t0); !ok {
		t.Fatal("request within token budget should be allowed")
	}
	lim.ChargeTokens("k3", 100, t0)
	if ok, reason, retry := lim.Allow("k3", 0, 0, 100, t0.Add(time.Hour)); ok || retry < 1 {
		t.Fatalf("request over token budget should be rejected, got ok=%v reason=%q retry=%d", ok, reason, retry)
	}
	if ok, _, _ := lim.Allow("k3", 0, 0, 100, t0.Add(24*time.Hour)); !ok {
		t.Fatal("token budget should reset on the next UTC day")
	}

	ChargeTokens(lim.WithTokenChargeSink(context.Background(), "k4"), 25)
	lim.mu.Lock()
	got := lim.buckets["k4"].dayTokens
	lim.mu.Unlock()
	if got != 25 {
		t.Fatalf("token sink charged %d, want 25", got)
	}
}

func TestAllowSubjectUnlimitedCreatesNoBucket(t *testing.T) {
	lim := NewKeyRateLimiter()
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if ok, _, _ := lim.AllowSubject("provider-x", 0, 0, 0, t0, "Provider"); !ok {
		t.Fatal("unset limits must allow the request")
	}
	lim.mu.Lock()
	_, exists := lim.buckets["provider-x"]
	lim.mu.Unlock()
	if exists {
		t.Fatal("unlimited provider must not create a limiter bucket")
	}
}

func TestAllowSubjectUsesProviderLabel(t *testing.T) {
	lim := NewKeyRateLimiter()
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if ok, _, _ := lim.AllowSubject("provider-y", 1, 0, 0, t0, "Provider"); !ok {
		t.Fatal("first provider request should be allowed")
	}
	ok, reason, retry := lim.AllowSubject("provider-y", 1, 0, 0, t0.Add(time.Second), "Provider")
	if ok || retry < 1 {
		t.Fatalf("second provider request should be rejected, got ok=%v retry=%d", ok, retry)
	}
	if !strings.Contains(reason, "Provider rate limit exceeded") {
		t.Fatalf("reason = %q, want Provider label", reason)
	}
}

func TestRequireApiKeyRejectsExpiredAndEnforcesRPM(t *testing.T) {
	database, cleanup := setupTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	if _, err := repo.CreateApiKeyWithDetails("id-exp", "sk-expired-key", "Expired"); err != nil {
		t.Fatalf("create expired key: %v", err)
	}
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	if err := repo.UpdateApiKeyLimits("id-exp", &past, nil, nil, nil); err != nil {
		t.Fatalf("set expiry: %v", err)
	}

	if _, err := repo.CreateApiKeyWithDetails("id-rpm", "sk-rpm-key", "Limited"); err != nil {
		t.Fatalf("create rpm key: %v", err)
	}
	rpm := 1
	if err := repo.UpdateApiKeyLimits("id-rpm", nil, &rpm, nil, nil); err != nil {
		t.Fatalf("set rpm: %v", err)
	}

	handler := RequireApiKey(repo)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Expired key -> 401
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-expired-key")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired key status = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}

	// RPM=1 -> 1st succeeds (200), 2nd rejected (429 + Retry-After)
	req1 := httptest.NewRequest("GET", "/v1/models", nil)
	req1.Header.Set("Authorization", "Bearer sk-rpm-key")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("1st rpm request status = %d, want 200", rec1.Code)
	}

	req2 := httptest.NewRequest("GET", "/v1/models", nil)
	req2.Header.Set("Authorization", "Bearer sk-rpm-key")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd rpm request status = %d, want 429 (%s)", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 response")
	}
}

func TestRequireApiKeyEnforcesDailyTokenBudget(t *testing.T) {
	database, cleanup := setupTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	if _, err := repo.CreateApiKeyWithDetails("id-tokens", "sk-token-key", "Token Limited"); err != nil {
		t.Fatalf("create token key: %v", err)
	}
	tokens := 10
	if err := repo.UpdateApiKeyLimits("id-tokens", nil, nil, nil, &tokens); err != nil {
		t.Fatalf("set token limit: %v", err)
	}

	handler := RequireApiKey(repo)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ChargeTokens(r.Context(), 10)
		w.WriteHeader(http.StatusOK)
	}))

	req1 := httptest.NewRequest("GET", "/v1/models", nil)
	req1.Header.Set("Authorization", "Bearer sk-token-key")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first token request status = %d, want 200", rec1.Code)
	}

	req2 := httptest.NewRequest("GET", "/v1/models", nil)
	req2.Header.Set("Authorization", "Bearer sk-token-key")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second token request status = %d, want 429 (%s)", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After on token-limit 429")
	}
}

// TestUsageSnapshotReadsWithoutRecording guards the dashboard contract: the
// Provider Limits card must be able to read counters, and that read must never
// become a side effect. If Usage created a bucket, an unlimited provider would
// start accumulating state just because someone opened its page, which is
// exactly what TestAllowSubjectUnlimitedCreatesNoBucket forbids for Allow.
func TestUsageSnapshotReadsWithoutRecording(t *testing.T) {
	lim := NewKeyRateLimiter()
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	if got := lim.Usage("provider-x", t0); got != (SubjectUsage{}) {
		t.Fatalf("unknown key usage = %+v, want zero value", got)
	}
	lim.mu.Lock()
	_, exists := lim.buckets["provider-x"]
	lim.mu.Unlock()
	if exists {
		t.Fatal("reading usage must not create a bucket")
	}

	lim.AllowSubject("provider-x", 5, 5, 100, t0, "Provider")
	lim.AllowSubject("provider-x", 5, 5, 100, t0.Add(10*time.Second), "Provider")
	lim.ChargeTokens("provider-x", 40, t0)

	// The read itself must not count as a hit either.
	got := lim.Usage("provider-x", t0.Add(20*time.Second))
	want := SubjectUsage{MinuteHits: 2, DayRequests: 2, DayTokens: 40, DayKey: "2026-11-30"}
	if got != want {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
	if again := lim.Usage("provider-x", t0.Add(30*time.Second)); again.MinuteHits != 2 {
		t.Fatalf("second read changed the RPM window: %+v", again)
	}

	// A stale day key must report zero counters, because Allow would have reset
	// them before counting. Reporting yesterday's total would overstate usage.
	next := lim.Usage("provider-x", t0.Add(24*time.Hour))
	if next.DayRequests != 0 || next.DayTokens != 0 {
		t.Fatalf("usage on the next UTC day = %+v, want zeroed daily counters", next)
	}
	// The sliding minute window is independent of the day rollover.
	if next.MinuteHits != 0 {
		t.Fatalf("minute hits after a day = %d, want 0", next.MinuteHits)
	}
}
