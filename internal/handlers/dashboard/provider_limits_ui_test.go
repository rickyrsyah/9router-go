package dashboard

import (
	"strings"
	"testing"
)

// The Provider Limits card must be wired to the settings API. A card that reads
// the stored values but never persists them, or fields with no input, would
// leave the limits unreachable from the dashboard.
func TestProviderLimitsCardIsWired(t *testing.T) {
	ui := readEmbeddedUI(t)

	for _, want := range []string{
		"Provider Limits",
		`id="prov-max-rpm"`,
		`id="prov-max-rpd"`,
		`id="prov-max-tokens"`,
		"function saveProviderLimits(",
		"maxRpm:",
		"maxRpd:",
		"maxTokensPerDay:",
		"Empty or 0 means unlimited",
	} {
		if !strings.Contains(ui, want) {
			t.Errorf("provider limits UI is missing %q", want)
		}
	}

	if !strings.Contains(ui, `onchange="saveProviderLimits('`) {
		t.Error("limit inputs are not bound to saveProviderLimits")
	}
	if !strings.Contains(ui, "strat.maxRpm") || !strings.Contains(ui, "strat.maxRpd") || !strings.Contains(ui, "strat.maxTokensPerDay") {
		t.Error("the card does not render stored limit values")
	}
}
