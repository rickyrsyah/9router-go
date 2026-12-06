package dashboard

import (
	"strings"
	"testing"
)

// Test All Models must use the guarded batch endpoint. The old per-model loop
// returned a response for every probe and let auto-disable act on provider
// throttling instead of a real model rejection.
func TestUITestAllModelsUsesGuardedBatch(t *testing.T) {
	ui := readEmbeddedUI(t)
	fn := extractFunction(t, ui, "testAllModels")

	for _, want := range []string{
		"/test-models",
		"successQuorum: 1",
		"delayMs: 500",
		"summary.stoppedEarly",
		"summary.abortedReason",
	} {
		if !strings.Contains(fn, want) {
			t.Errorf("testAllModels lacks %q", want)
		}
	}
	if strings.Contains(fn, "/api/dashboard/models/test") {
		t.Error("testAllModels still calls the per-model endpoint")
	}
}
