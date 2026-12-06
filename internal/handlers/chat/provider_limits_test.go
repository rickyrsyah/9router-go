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
