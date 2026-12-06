package dashboard

import (
	"strings"
	"testing"
)

// The combo editor and the server whitelist must agree on the strategies a
// user can select. A strategy the UI can select but the server rejects is a
// dead option; a server strategy the UI cannot select is unreachable from the
// dashboard.
func TestComboStrategyWhitelistMatchesUI(t *testing.T) {
	ui := readEmbeddedUI(t)

	required := []string{
		"fallback", "round-robin", "capacity", "context-optimized",
		"least-used", "p2c", "random", "strict-random", "lkgp", "fusion",
	}
	for _, strategy := range required {
		if !comboStrategies[strategy] {
			t.Errorf("server whitelist is missing %q", strategy)
		}
		if !strings.Contains(ui, `value="`+strategy+`"`) {
			t.Errorf("combo editor is missing option %q", strategy)
		}
	}

	// "priority" is a legacy alias for "fallback". The server accepts it, but
	// the editor only offers the canonical name.
	if !comboStrategies["priority"] {
		t.Error("server whitelist dropped the legacy priority alias")
	}
	for strategy := range comboStrategies {
		if strategy == "priority" {
			continue
		}
		if !strings.Contains(ui, `value="`+strategy+`"`) {
			t.Errorf("server strategy %q has no combo editor option", strategy)
		}
	}

	// The JS guard decides whether an existing combo is selectable when the
	// modal opens. Keep every advertised strategy in it.
	jsStart := strings.Index(ui, "const COMBO_STRATEGIES = new Set([")
	if jsStart < 0 {
		t.Fatal("COMBO_STRATEGIES set not found")
	}
	jsBlock := ui[jsStart:]
	if end := strings.Index(jsBlock, "]);"); end >= 0 {
		jsBlock = jsBlock[:end]
	}
	for _, strategy := range required {
		if !strings.Contains(jsBlock, `"`+strategy+`"`) {
			t.Errorf("COMBO_STRATEGIES is missing %q", strategy)
		}
	}
}
