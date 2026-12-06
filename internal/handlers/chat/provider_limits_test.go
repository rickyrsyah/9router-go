package chat

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
)

// TestProviderLimitDeniesBeforeUpstreamAndSkipsLock is the contract that matters
// operationally: the provider-wide budget is checked before any account is
// contacted, and a local denial must not cool down an account that never failed.
func TestProviderLimitDeniesBeforeUpstreamAndSkipsLock(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":0,"model":"deepseek-chat","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()

	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	if _, err := database.Exec(`DELETE FROM providerConnections WHERE id IN ('conn-1','conn-2')`); err != nil {
		t.Fatalf("clear seeded connections: %v", err)
	}
	data, _ := json.Marshal(map[string]any{"apiKey": "sk-test", "baseUrl": upstream.URL})
	if _, err := database.Exec(
		`INSERT INTO providerConnections (id, provider, authType, name, priority, isActive, data, createdAt, updatedAt)
		 VALUES ('acct-1', 'deepseek', 'apikey', 'acct', 1, 1, ?, '2026-07-18T00:00:00Z', '2026-07-18T00:00:00Z')`,
		string(data)); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	repo := db.NewRepo(database)
	if err := repo.SaveSettingsData(&db.SettingsData{
		ProviderStrategies: map[string]db.ProviderStrategy{
			"deepseek": {MaxRpm: 1},
		},
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	h := NewChatHandler(repo)
	body := []byte(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	first := httptest.NewRecorder()
	if err := h.handleAccountFallback(context.Background(), first, "deepseek", "deepseek-chat", "", body, false, false, "/v1/chat/completions"); err != nil {
		t.Fatalf("first request should be allowed: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits after first request = %d, want 1", got)
	}

	second := httptest.NewRecorder()
	err := h.handleAccountFallback(context.Background(), second, "deepseek", "deepseek-chat", "", body, false, false, "/v1/chat/completions")
	if err == nil {
		t.Fatal("second request should be denied by the provider RPM limit")
	}
	var ue *upstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("denial error = %T, want *upstreamError", err)
	}
	if ue.StatusCode != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", ue.StatusCode)
	}
	if !ue.SkipLock {
		t.Error("provider denial must set SkipLock so the account is not cooled down")
	}
	if ue.RetryAfter <= 0 {
		t.Errorf("RetryAfter = %d, want a positive hint", ue.RetryAfter)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("upstream hits after denial = %d, want 1 (no second call)", got)
	}

	locked, lerr := repo.IsConnectionModelLocked("acct-1", "deepseek-chat")
	if lerr != nil {
		t.Fatalf("IsConnectionModelLocked: %v", lerr)
	}
	if locked {
		t.Error("account must not be locked by a provider-wide rejection")
	}
}

// TestChargeProviderTokensOnlyWhenConfigured proves an unlimited provider never
// accumulates counters, and a configured one blocks once the day budget is met.
func TestChargeProviderTokensOnlyWhenConfigured(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)

	unlimited := NewChatHandler(repo)
	unlimited.ChargeProviderTokens("deepseek", 1_000_000, time.Now())
	if allowed, _, _ := unlimited.CheckProviderLimit("deepseek"); !allowed {
		t.Fatal("unconfigured provider must stay unlimited after charging")
	}

	if err := repo.SaveSettingsData(&db.SettingsData{
		ProviderStrategies: map[string]db.ProviderStrategy{
			"deepseek": {MaxTokensPerDay: 10},
		},
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	h := NewChatHandler(repo)
	now := time.Now()
	h.ChargeProviderTokens("deepseek", 5, now)
	if allowed, _, _ := h.CheckProviderLimit("deepseek"); !allowed {
		t.Fatal("5 of 10 tokens should still be allowed")
	}
	h.ChargeProviderTokens("deepseek", 5, now)
	if allowed, _, _ := h.CheckProviderLimit("deepseek"); allowed {
		t.Fatal("a full daily token budget must deny the next request")
	}
}

// TestComboSkipsLimitedProvider proves the second combo seat still serves the
// request after the first provider's budget is exhausted.
func TestComboSkipsLimitedProvider(t *testing.T) {
	var deepseekHits, groqHits atomic.Int32
	deepseek := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deepseekHits.Add(1)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"choices":[{"message":{"content":"deepseek"}}]}`))
	}))
	defer deepseek.Close()
	groq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		groqHits.Add(1)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":"chatcmpl-groq","object":"chat.completion","model":"llama-3-70b","choices":[{"index":0,"message":{"role":"assistant","content":"groq served"},"finish_reason":"stop"}]}`))
	}))
	defer groq.Close()

	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	if _, err := database.Exec(`DELETE FROM providerConnections WHERE id IN ('conn-1','conn-2')`); err != nil {
		t.Fatalf("clear seeded connections: %v", err)
	}
	seedConnDB(t, database, "deepseek", "conn-deepseek", "sk-deepseek", deepseek.URL)
	seedConnDB(t, database, "groq", "conn-groq", "sk-groq", groq.URL)

	repo := db.NewRepo(database)
	if err := repo.SaveSettingsData(&db.SettingsData{
		ProviderStrategies: map[string]db.ProviderStrategy{
			"deepseek": {MaxRpm: 1},
		},
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	h := NewChatHandler(repo)
	if allowed, _, _ := h.CheckProviderLimit("deepseek"); !allowed {
		t.Fatal("priming the deepseek bucket should be allowed")
	}

	comboModels := []string{"deepseek/deepseek-chat", "groq/llama-3-70b"}
	req := map[string]any{
		"model":      "deepseek-chat",
		"max_tokens": 100,
		"messages":   []map[string]any{{"role": "user", "content": "hi"}},
	}
	rec := httptest.NewRecorder()
	h.handleMessagesComboFallback(context.Background(), rec, req, comboModels, "fallback", false, "combo-limit", 0)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := deepseekHits.Load(); got != 0 {
		t.Errorf("limited provider hits = %d, want 0", got)
	}
	if got := groqHits.Load(); got != 1 {
		t.Errorf("healthy provider hits = %d, want 1", got)
	}
}

// TestComboLockRetryableIgnoresLocalDenial guards the combo path: a local 429
// carries SkipLock and must leave the connection untouched.
func TestComboLockRetryableIgnoresLocalDenial(t *testing.T) {
	h := &ChatHandler{}
	exclude := []string{}
	h.comboLockRetryable(&exclude, "acct-1", "deepseek", "deepseek-chat", &upstreamError{
		StatusCode: http.StatusTooManyRequests,
		SkipLock:   true,
	})
	if len(exclude) != 0 {
		t.Fatalf("excludeIDs = %v, want empty for a local denial", exclude)
	}
}

// TestProviderLimitSnapshotReportsConfiguredBudgetsAndCounters proves the
// dashboard reads the same bucket the enforcement path fills, through an alias.
// A snapshot built from a second limiter would always read zero, which is the
// failure mode the single-instance wiring exists to prevent.
func TestProviderLimitSnapshotReportsConfiguredBudgetsAndCounters(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)

	if err := repo.SaveSettingsData(&db.SettingsData{
		ProviderStrategies: map[string]db.ProviderStrategy{
			"antigravity": {MaxRpm: 2, MaxRpd: 10, MaxTokensPerDay: 100},
		},
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	h := NewChatHandler(repo)

	// Limits resolve through the alias even though the snapshot is asked for
	// the short id, mirroring a dashboard opened at /provider/ag.
	snap := h.ProviderLimitSnapshot("ag")
	if snap.MaxRpm != 2 || snap.MaxRpd != 10 || snap.MaxTokensPerDay != 100 {
		t.Fatalf("snapshot budgets = %+v, want rpm=2 rpd=10 tokens=100", snap)
	}
	if snap.RPM != 0 || snap.RPD != 0 || snap.TokensToday != 0 {
		t.Fatalf("idle provider snapshot = %+v, want zero counters", snap)
	}

	if ok, _, _ := h.CheckProviderLimit("antigravity"); !ok {
		t.Fatal("first request should be allowed")
	}
	if ok, _, _ := h.CheckProviderLimit("ag"); !ok {
		t.Fatal("second request should be allowed")
	}
	h.ChargeProviderTokens("antigravity", 40, time.Now())

	snap = h.ProviderLimitSnapshot("ag")
	if snap.RPM != 2 || snap.RPD != 2 {
		t.Fatalf("snapshot counters = rpm:%d rpd:%d, want 2/2", snap.RPM, snap.RPD)
	}
	if snap.TokensToday != 40 {
		t.Fatalf("snapshot tokens = %d, want 40", snap.TokensToday)
	}
	if snap.DayKey == "" {
		t.Fatal("snapshot should report the UTC day its counters belong to")
	}
}

// TestProviderLimitSnapshotUnlimitedCreatesNoBucket keeps the read path inert:
// opening the dashboard for a provider without limits must not start counting.
func TestProviderLimitSnapshotUnlimitedCreatesNoBucket(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	h := NewChatHandler(db.NewRepo(database))

	snap := h.ProviderLimitSnapshot("groq")
	if snap.MaxRpm != 0 || snap.RPM != 0 || snap.DayKey != "" {
		t.Fatalf("unlimited snapshot = %+v, want zero value", snap)
	}
	// A nil handler (dashboard not wired) must not panic either.
	var unwired *ChatHandler
	if got := unwired.ProviderLimitSnapshot("groq"); got.MaxRpm != 0 {
		t.Fatalf("nil handler snapshot = %+v, want zero value", got)
	}
}
