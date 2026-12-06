package db

import (
	json "encoding/json/v2"
	"testing"
)

func TestProviderStrategyLimitsRoundTrip(t *testing.T) {
	repo := newSettingsRepo(t)
	original := ProviderStrategy{
		MaxRpm:          60,
		MaxRpd:          1000,
		MaxTokensPerDay: 250000,
		Extra:           map[string]any{"strictModelAssignment": true},
	}
	if err := repo.saveSettings(&SettingsData{
		ProviderStrategies: map[string]ProviderStrategy{"openrouter": original},
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	got, err := repo.GetSettings()
	if err != nil {
		t.Fatalf("get settings: %v", err)
	}
	strat := got.ProviderStrategies["openrouter"]
	if strat.MaxRpm != 60 || strat.MaxRpd != 1000 || strat.MaxTokensPerDay != 250000 {
		t.Fatalf("limits = rpm:%d rpd:%d tokens:%d, want 60/1000/250000",
			strat.MaxRpm, strat.MaxRpd, strat.MaxTokensPerDay)
	}
	if strat.Extra["strictModelAssignment"] != true {
		t.Fatalf("foreign strategy key was dropped: %#v", strat.Extra)
	}
}

func TestProviderStrategyZeroLimitsAreUnlimitedAndPrunable(t *testing.T) {
	if !(ProviderStrategy{}).IsEmpty() {
		t.Fatal("a zero provider strategy must count as empty")
	}
	for _, strat := range []ProviderStrategy{
		{MaxRpm: 1},
		{MaxRpd: 1},
		{MaxTokensPerDay: 1},
	} {
		if strat.IsEmpty() {
			t.Fatalf("strategy %+v must not be pruned", strat)
		}
	}

	encoded, err := json.Marshal(ProviderStrategy{MaxRpm: 0, MaxRpd: 0, MaxTokensPerDay: 0})
	if err != nil {
		t.Fatalf("marshal zero limits: %v", err)
	}
	if string(encoded) != "{}" {
		t.Fatalf("zero limits encoded as %s, want {}", encoded)
	}
}

func TestProviderStrategyRejectsNegativeLimits(t *testing.T) {
	var strat ProviderStrategy
	if err := json.Unmarshal([]byte(`{"maxRpm":-1}`), &strat); err == nil {
		t.Fatal("negative maxRpm must be rejected")
	}
	if err := json.Unmarshal([]byte(`{"maxTokensPerDay":1.5}`), &strat); err == nil {
		t.Fatal("fractional maxTokensPerDay must be rejected")
	}
}
