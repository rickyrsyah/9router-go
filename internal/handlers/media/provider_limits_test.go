package media

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/dbtest"
	"9router/proxy/internal/handlers/chat"
)

// TestProviderLimitBlocksEmbeddingsBeforeForward proves the media path shares
// the provider budget: the second request is rejected locally and the upstream
// sees exactly one call.
func TestProviderLimitBlocksEmbeddingsBeforeForward(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"deepseek-chat"}`))
	}))
	defer upstream.Close()

	tmpFile, err := os.CreateTemp("", "test_media_limit_*.sqlite")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	tmpFile.Close()
	database, err := db.OpenDatabase(tmpFile.Name())
	if err != nil {
		os.Remove(tmpFile.Name())
		t.Fatalf("open database: %v", err)
	}
	defer func() {
		database.Close()
		os.Remove(tmpFile.Name())
	}()
	if err := dbtest.CreateTables(database); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	if _, err := database.Exec(
		`INSERT INTO providerConnections (id, provider, authType, name, priority, isActive, data, createdAt, updatedAt)
		 VALUES ('acct-1', 'deepseek', 'apikey', 'acct', 1, 1, ?, '2026-07-18T00:00:00Z', '2026-07-18T00:00:00Z')`,
		`{"apiKey":"sk-test","baseUrl":"`+upstream.URL+`"}`); err != nil {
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
	handler := NewMediaHandler(repo, nil, chat.NewChatHandler(repo))

	body := `{"model":"deepseek/deepseek-chat","input":"hello"}`
	first := httptest.NewRecorder()
	handler.HandleEmbeddings(first, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(body)))
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200: %s", first.Code, first.Body.String())
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits after first request = %d, want 1", got)
	}

	second := httptest.NewRecorder()
	handler.HandleEmbeddings(second, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(body)))
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429: %s", second.Code, second.Body.String())
	}
	if second.Header().Get("Retry-After") == "" {
		t.Error("a provider denial must carry Retry-After")
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("upstream hits after denial = %d, want 1 (no second call)", got)
	}
}
