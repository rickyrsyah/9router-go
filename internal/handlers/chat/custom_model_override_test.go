package chat

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/providers"
)

// A capability pin made in the dashboard's model editor is stored under the
// provider node's storage id, because that is the key the editor and
// GET /api/models/caps address. /v1/models publishes the same row under the
// node's prefix, so resolving the capability with the prefix alone missed the
// pin and advertised the detected value the operator had just corrected.
func TestCustomModelCapabilityOverrideAppliesFromNodeID(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	providers.ClearCustomModelCaps()
	t.Cleanup(providers.ClearCustomModelCaps)
	if _, err := database.Exec(`INSERT INTO providerNodes (id, type, name, data, createdAt, updatedAt) VALUES
		('node-nara', 'openai-compatible', 'Nara AI', '{"prefix":"nara","apiType":"openai-compatible"}', '2026-07-18T00:00:00Z', '2026-07-18T00:00:00Z')`); err != nil {
		t.Fatalf("seed providerNode: %v", err)
	}
	if _, err := database.Exec(`INSERT INTO kv (scope, key, value) VALUES ('customModels', 'node-nara|my-custom-model|llm', ?)`,
		`{"providerAlias":"node-nara","id":"my-custom-model","type":"llm","name":"my-custom-model"}`); err != nil {
		t.Fatalf("seed customModels: %v", err)
	}
	// No connection row on purpose: this is the loose-custom path
	// (appendLooseCustomModels), the one that resolved the capability with the
	// node's prefix instead of its storage id. The test DB seeds connections,
	// so they are cleared here to reach it.
	if _, err := database.Exec(`DELETE FROM providerConnections`); err != nil {
		t.Fatalf("clear connections: %v", err)
	}
	if _, err := database.Exec(`INSERT INTO model_cap_overrides (provider, model, caps_override, updated_at) VALUES ('node-nara','my-custom-model','{"vision":true,"contextWindow":777777}','2026-12-08T00:00:00Z')`); err != nil {
		t.Fatalf("seed override: %v", err)
	}
	repo := db.NewRepo(database)
	providers.InstallModelCapsOverrideLoader(func() (map[string]string, error) {
		return repo.AllModelCapOverrides()
	})
	t.Cleanup(func() {
		providers.InstallModelCapsOverrideLoader(func() (map[string]string, error) { return nil, nil })
	})
	handler := NewChatHandler(repo)
	w := httptest.NewRecorder()
	handler.HandleModels(w, httptest.NewRequest("GET", "/v1/models", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	entry := findModelInfo(t, w.Body.Bytes(), "nara/my-custom-model")
	if got := int(entry["context_length"].(float64)); got != 777777 {
		t.Errorf("context_length = %d, want the pinned 777777", got)
	}
	caps, ok := entry["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("entry carries no capabilities block: %v", entry)
	}
	if got := int(caps["contextWindow"].(float64)); got != 777777 {
		t.Errorf("capabilities.contextWindow = %d, want the pinned 777777", got)
	}
	if got, _ := caps["vision"].(bool); !got {
		t.Error("capabilities.vision = false, want the pinned true")
	}
}
