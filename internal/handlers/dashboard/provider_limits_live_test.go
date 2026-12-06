package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlers/chat"
)

// TestProviderLimitsEndpointReportsLimitsAndUsage locks the contract the
// Provider Limits tab renders: configured budgets, live counters, and a
// percentage per dimension. A payload missing any of the three would leave the
// card showing inputs with no measurement beside them, which is the gap this
// endpoint exists to close.
func TestProviderLimitsEndpointReportsLimitsAndUsage(t *testing.T) {
	h, repo, r := setupTestDashboard(t)
	if err := repo.SaveSettingsData(&db.SettingsData{
		ProviderStrategies: map[string]db.ProviderStrategy{
			"deepseek": {MaxRpm: 4, MaxRpd: 8, MaxTokensPerDay: 1000},
		},
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	// Same instance the engine enforces with: a second ChatHandler would have
	// its own in-memory limiter and always read zero.
	ch := chat.NewChatHandler(repo)
	h.SetChatHandler(ch)
	if ok, _, _ := ch.CheckProviderLimit("deepseek"); !ok {
		t.Fatal("priming request should be allowed")
	}
	ch.ChargeProviderTokens("deepseek", 250, time.Now())

	req := httptest.NewRequest("GET", "/api/dashboard/providers/deepseek/limits", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}

	var got providerLimitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v (%s)", err, w.Body.String())
	}
	if !got.Live {
		t.Error("live = false, want true once a chat handler is wired")
	}
	if got.Limits.MaxRpm != 4 || got.Limits.MaxRpd != 8 || got.Limits.MaxTokensPerDay != 1000 {
		t.Fatalf("limits = %+v, want 4/8/1000", got.Limits)
	}
	if got.Usage.Rpm != 1 || got.Usage.Rpd != 1 {
		t.Errorf("usage rpm/rpd = %d/%d, want 1/1", got.Usage.Rpm, got.Usage.Rpd)
	}
	if got.Usage.TokensToday != 250 {
		t.Errorf("usage tokens = %d, want 250", got.Usage.TokensToday)
	}
	if got.Percent == nil || got.Percent.Rpm == nil || got.Percent.Rpd == nil || got.Percent.TokensToday == nil {
		t.Fatalf("percent = %+v, want all three dimensions", got.Percent)
	}
	if want := 25.0; *got.Percent.Rpm != want {
		t.Errorf("rpm percent = %v, want %v", *got.Percent.Rpm, want)
	}
	if want := 12.5; *got.Percent.Rpd != want {
		t.Errorf("rpd percent = %v, want %v", *got.Percent.Rpd, want)
	}
	if want := 25.0; *got.Percent.TokensToday != want {
		t.Errorf("token percent = %v, want %v", *got.Percent.TokensToday, want)
	}
	if got.ResetAt == "" {
		t.Error("resetAt must name the next UTC midnight so the card can say when counters clear")
	}
}

// TestProviderLimitsEndpointUnlimitedHasNoPercent keeps an unlimited dimension
// from rendering a 0% bar: there is no ceiling, so there is no proportion.
func TestProviderLimitsEndpointUnlimitedHasNoPercent(t *testing.T) {
	_, repo, r := setupTestDashboard(t)
	if err := repo.SaveSettingsData(&db.SettingsData{
		ProviderStrategies: map[string]db.ProviderStrategy{
			"groq": {MaxRpd: 10},
		},
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	req := httptest.NewRequest("GET", "/api/dashboard/providers/groq/limits", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}

	var got providerLimitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Percent == nil {
		t.Fatal("percent object must always be present")
	}
	if got.Percent.Rpm != nil || got.Percent.TokensToday != nil {
		t.Errorf("unlimited dimensions carried a percentage: %+v", got.Percent)
	}
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	pct := raw["percent"].(map[string]any)
	if v, ok := pct["rpm"]; !ok || v != nil {
		t.Errorf("unlimited rpm must serialize as null, got %v (present=%v)", v, ok)
	}
}

// TestProviderLimitsTabIsSeparateFromProxy guards the move this change makes:
// the limits card must live in its own dt-limits panel between Available Models
// and Proxy Routing, not inside the proxy card.
func TestProviderLimitsTabIsSeparateFromProxy(t *testing.T) {
	ui := readEmbeddedUI(t)

	if !strings.Contains(ui, `id="dt-limits"`) {
		t.Fatal("dt-limits panel missing: the tab would open onto nothing")
	}
	if !strings.Contains(ui, `onclick="showDetailTab(this,'limits')"`) {
		t.Fatal("provider limits tab button missing")
	}
	if !strings.Contains(ui, "function renderProviderLimitsCard(") {
		t.Fatal("renderProviderLimitsCard missing")
	}
	if !strings.Contains(ui, "function loadProviderLimits(") {
		t.Fatal("loadProviderLimits missing: the live counters would never be fetched")
	}
	if !strings.Contains(ui, "/limits`") {
		t.Fatal("the card does not call the /limits endpoint")
	}
	// The live rows must carry a percentage, which is the requested reading.
	if !strings.Contains(ui, "% used") {
		t.Error("live rows do not render a percentage")
	}

	// Tab order: models before limits before proxy. Checked inside the tab bar
	// itself — the button templates are declared before it, so a whole-file
	// Index would compare definition order, not rendered order.
	tabBarStart := strings.Index(ui, `<div class="detail-tabs">`)
	if tabBarStart < 0 {
		t.Fatal("detail tab bar not found")
	}
	tabBarEnd := strings.Index(ui[tabBarStart:], `id="dt-conn"`)
	if tabBarEnd < 0 {
		t.Fatal("tab bar end marker not found")
	}
	tabBar := ui[tabBarStart : tabBarStart+tabBarEnd]
	iModels := strings.Index(tabBar, `showDetailTab(this,'models')`)
	iLimits := strings.Index(tabBar, `${limitsTabBtn}`)
	iProxy := strings.Index(tabBar, `${proxyTabBtn}`)
	if iModels < 0 || iLimits < 0 || iProxy < 0 {
		t.Fatalf("tab buttons missing from the tab bar: models=%d limits=%d proxy=%d", iModels, iLimits, iProxy)
	}
	if !(iModels < iLimits && iLimits < iProxy) {
		t.Errorf("tab order is models=%d limits=%d proxy=%d, want models < limits < proxy", iModels, iLimits, iProxy)
	}

	// The proxy card must no longer own the limit inputs.
	proxyCard := functionBody(t, ui, "function renderNoAuthProxyCard(")
	if strings.Contains(proxyCard, `id="prov-max-rpm"`) {
		t.Error("renderNoAuthProxyCard still renders the Provider Limits inputs")
	}
	if strings.Contains(proxyCard, "Provider Limits") {
		t.Error("renderNoAuthProxyCard still renders a Provider Limits section")
	}
}

// The existing wiring test asserts the input ids and save hook, which must
// survive the move intact. This pins that they are now inside the new card.
func TestProviderLimitsInputsLiveInTheLimitsCard(t *testing.T) {
	ui := readEmbeddedUI(t)
	card := functionBody(t, ui, "function renderProviderLimitsCard(")
	for _, want := range []string{
		`id="prov-max-rpm"`,
		`id="prov-max-rpd"`,
		`id="prov-max-tokens"`,
		"saveProviderLimits(",
		"Empty or 0 means unlimited",
	} {
		if !strings.Contains(card, want) {
			t.Errorf("limits card is missing %q", want)
		}
	}
}
