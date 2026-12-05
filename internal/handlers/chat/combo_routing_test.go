package chat

import (
	"math/rand"
	"reflect"
	"testing"
)

func comboRng(h *ChatHandler, seed int64) {
	rt := h.getComboRuntime()
	rt.mu.Lock()
	rt.rng = rand.New(rand.NewSource(seed))
	rt.mu.Unlock()
}

func TestRankComboLeastUsed(t *testing.T) {
	h := NewChatHandler(nil)
	models := []string{"a/x", "b/y", "c/z"}

	// Give the first entry one completed attempt and one in-flight attempt.
	finish := h.beginComboEntry("combo", "a/x")
	finish()
	finish = h.beginComboEntry("combo", "a/x")

	got := rankComboByStrategy(h, "least-used", models, "combo", 0)
	if want := []string{"b/y", "c/z", "a/x"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("least-used = %v, want %v", got, want)
	}
	finish()
}

func TestRankComboP2CPicksLighterOfTwo(t *testing.T) {
	h := NewChatHandler(nil)
	models := []string{"a/x", "b/y"}
	comboRng(h, 1)

	finish := h.beginComboEntry("combo", "a/x")
	finish()
	finish = h.beginComboEntry("combo", "a/x")

	got := rankComboByStrategy(h, "p2c", models, "combo", 0)
	if got[0] != "b/y" {
		t.Fatalf("p2c put loaded entry first: %v", got)
	}
	if !reflect.DeepEqual(sortedCopy(got), sortedCopy(models)) {
		t.Fatalf("p2c changed the entry set: %v", got)
	}
	finish()
}

func TestRankComboLKGP(t *testing.T) {
	h := NewChatHandler(nil)
	models := []string{"a/x", "b/y", "c/z"}
	h.noteComboSuccess("combo", "b/y")

	got := rankComboByStrategy(h, "lkgp", models, "combo", 0)
	if want := []string{"b/y", "a/x", "c/z"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lkgp = %v, want %v", got, want)
	}
	if models[0] != "a/x" {
		t.Fatal("lkgp mutated the caller's slice")
	}

	h.noteComboFailure("combo", "b/y")
	got = rankComboByStrategy(h, "lkgp", models, "combo", 0)
	if !reflect.DeepEqual(got, models) {
		t.Fatalf("lkgp after failure = %v, want configured order", got)
	}
}

func TestRankComboContextOptimized(t *testing.T) {
	models := []string{"anthropic/claude-3", "deepseek/deepseek-chat", "openai/gpt-4.1"}
	got := rankComboContextOptimized(models, 100_000)
	want := []string{"openai/gpt-4.1", "deepseek/deepseek-chat", "anthropic/claude-3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("context-optimized = %v, want %v", got, want)
	}

	// All windows are too small: the largest goes first.
	got = rankComboContextOptimized(models, 500_000)
	want = []string{"anthropic/claude-3", "deepseek/deepseek-chat", "openai/gpt-4.1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("context-optimized too-small = %v, want %v", got, want)
	}
}

func TestContextClass(t *testing.T) {
	if c := contextClass(0, 10); c != 1 {
		t.Fatalf("unknown window class = %d, want 1", c)
	}
	if c := contextClass(100, 100); c != 0 {
		t.Fatalf("fits exactly class = %d, want 0", c)
	}
	if c := contextClass(99, 100); c != 2 {
		t.Fatalf("too small class = %d, want 2", c)
	}
}

func TestRankComboRandom(t *testing.T) {
	h := NewChatHandler(nil)
	models := []string{"a/x", "b/y", "a/x", "c/z"}
	comboRng(h, 7)

	got := rankComboByStrategy(h, "random", models, "combo", 0)
	if len(got) != 3 {
		t.Fatalf("random did not deduplicate: %v", got)
	}
	if !reflect.DeepEqual(sortedCopy(got), []string{"a/x", "b/y", "c/z"}) {
		t.Fatalf("random changed the entry set: %v", got)
	}

	strict := rankComboByStrategy(h, "strict-random", models, "combo", 0)
	if len(strict) != len(models) {
		t.Fatalf("strict-random dropped duplicates: %v", strict)
	}
	if !reflect.DeepEqual(sortedCopy(strict), sortedCopy(models)) {
		t.Fatalf("strict-random changed the entry set: %v", strict)
	}
	if len(models) > 0 && &got[0] == &models[0] {
		t.Fatal("random returned the caller's backing array")
	}
}

func TestRankComboSingleAndEmpty(t *testing.T) {
	h := NewChatHandler(nil)
	for _, strategy := range []string{"random", "strict-random", "least-used", "p2c", "lkgp", "context-optimized"} {
		if got := rankComboByStrategy(h, strategy, []string{"a/x"}, "combo", 100); len(got) != 1 || got[0] != "a/x" {
			t.Fatalf("%s single = %v", strategy, got)
		}
		if got := rankComboByStrategy(h, strategy, nil, "combo", 100); got != nil {
			t.Fatalf("%s empty = %v", strategy, got)
		}
	}
}
