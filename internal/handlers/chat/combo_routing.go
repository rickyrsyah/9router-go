package chat

import (
	"math/rand"
	"sort"
	"sync"
	"time"

	"9router/proxy/internal/providers"
)

// comboEntryLoad is the routing state used by load-aware combo strategies.
type comboEntryLoad struct {
	InFlight int
	Attempts uint64
}

// comboRuntimeState is the per-combo routing state. It is process-local: a
// restart resets it, matching the existing in-memory rotation state.
type comboRuntimeState struct {
	InFlight map[string]int
	Attempts map[string]uint64
	LastGood string
}

// comboRuntime owns the live combo routing state and the RNG used by random
// strategies. One mutex keeps both consistent and makes tests deterministic by
// allowing the RNG to be replaced under the same lock.
type comboRuntime struct {
	mu     sync.Mutex
	rng    *rand.Rand
	states map[string]*comboRuntimeState
}

func newComboRuntime() *comboRuntime {
	return &comboRuntime{
		rng:    rand.New(rand.NewSource(time.Now().UnixNano())),
		states: make(map[string]*comboRuntimeState),
	}
}

func comboRuntimeKey(comboName string) string {
	if comboName == "" {
		return "__default__"
	}
	return comboName
}

// getComboRuntime initialises the runtime lazily. Tests build ChatHandler
// literals, so construction in NewChatHandler alone is not enough.
func (h *ChatHandler) getComboRuntime() *comboRuntime {
	h.comboRtOnce.Do(func() {
		if h.comboRt == nil {
			h.comboRt = newComboRuntime()
		}
	})
	return h.comboRt
}

func (rt *comboRuntime) stateLocked(comboName string) *comboRuntimeState {
	key := comboRuntimeKey(comboName)
	state, ok := rt.states[key]
	if !ok {
		state = &comboRuntimeState{
			InFlight: make(map[string]int),
			Attempts: make(map[string]uint64),
		}
		rt.states[key] = state
	}
	return state
}

// beginComboEntry marks an entry attempt as in flight and returns an idempotent
// finish function. Callers must call finish on every path that leaves the entry.
func (h *ChatHandler) beginComboEntry(comboName, entry string) func() {
	rt := h.getComboRuntime()
	rt.mu.Lock()
	state := rt.stateLocked(comboName)
	state.InFlight[entry]++
	state.Attempts[entry]++
	rt.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			rt.mu.Lock()
			if state.InFlight[entry] > 0 {
				state.InFlight[entry]--
			}
			rt.mu.Unlock()
		})
	}
}

func (h *ChatHandler) noteComboSuccess(comboName, entry string) {
	rt := h.getComboRuntime()
	rt.mu.Lock()
	rt.stateLocked(comboName).LastGood = entry
	rt.mu.Unlock()
}

func (h *ChatHandler) noteComboFailure(comboName, entry string) {
	rt := h.getComboRuntime()
	rt.mu.Lock()
	state := rt.stateLocked(comboName)
	if state.LastGood == entry {
		state.LastGood = ""
	}
	rt.mu.Unlock()
}

func (h *ChatHandler) comboLoadSnapshot(comboName string, models []string) map[string]comboEntryLoad {
	rt := h.getComboRuntime()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	state := rt.stateLocked(comboName)
	out := make(map[string]comboEntryLoad, len(models))
	for _, entry := range models {
		out[entry] = comboEntryLoad{
			InFlight: state.InFlight[entry],
			Attempts: state.Attempts[entry],
		}
	}
	return out
}

func (h *ChatHandler) comboLastGood(comboName string) string {
	rt := h.getComboRuntime()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.stateLocked(comboName).LastGood
}

func (h *ChatHandler) shuffleComboEntries(models []string) {
	rt := h.getComboRuntime()
	rt.mu.Lock()
	rt.rng.Shuffle(len(models), func(i, j int) { models[i], models[j] = models[j], models[i] })
	rt.mu.Unlock()
}

func (h *ChatHandler) sampleComboPair(n int) (int, int) {
	rt := h.getComboRuntime()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if n <= 1 {
		return 0, 0
	}
	i := rt.rng.Intn(n)
	j := rt.rng.Intn(n - 1)
	if j >= i {
		j++
	}
	return i, j
}

// stableComboOrder returns a copy in configured order. Every strategy must
// return a copy; the caller may mutate the result while the DB-backed combo
// slice is reused by another request.
func stableComboOrder(models []string) []string {
	out := make([]string, len(models))
	copy(out, models)
	return out
}

func dedupeComboEntries(models []string) []string {
	seen := make(map[string]bool, len(models))
	out := make([]string, 0, len(models))
	for _, entry := range models {
		if seen[entry] {
			continue
		}
		seen[entry] = true
		out = append(out, entry)
	}
	return out
}

func lessComboLoad(a, b comboEntryLoad) bool {
	if a.InFlight != b.InFlight {
		return a.InFlight < b.InFlight
	}
	return a.Attempts < b.Attempts
}

func rankComboLeastUsed(models []string, load map[string]comboEntryLoad) []string {
	out := stableComboOrder(models)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := load[out[i]], load[out[j]]
		if a.InFlight != b.InFlight {
			return a.InFlight < b.InFlight
		}
		return a.Attempts < b.Attempts
	})
	return out
}

func rankComboP2C(models []string, load map[string]comboEntryLoad, first, second int) []string {
	if len(models) <= 1 || first == second {
		return stableComboOrder(models)
	}
	winner, loser := first, second
	if lessComboLoad(load[models[second]], load[models[first]]) {
		winner, loser = second, first
	}
	out := make([]string, 0, len(models))
	out = append(out, models[winner], models[loser])
	for i, entry := range models {
		if i == winner || i == loser {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func rankComboLKGP(models []string, lastGood string) []string {
	out := stableComboOrder(models)
	if lastGood == "" {
		return out
	}
	for i, entry := range out {
		if entry != lastGood {
			continue
		}
		copy(out[1:i+1], out[:i])
		out[0] = entry
		return out
	}
	return out
}

// contextClass orders entries for a prompt of promptTokens:
//
//	0: window known and large enough, smallest first;
//	1: window unknown, configured order;
//	2: window known but too small, largest first.
func contextClass(window, promptTokens int) int {
	if window <= 0 {
		return 1
	}
	if promptTokens <= 0 || window >= promptTokens {
		return 0
	}
	return 2
}

func rankComboContextOptimized(models []string, promptTokens int) []string {
	out := stableComboOrder(models)
	if promptTokens <= 0 {
		return out
	}
	sort.SliceStable(out, func(i, j int) bool {
		wi := entryContextWindow(out[i])
		wj := entryContextWindow(out[j])
		ci, cj := contextClass(wi, promptTokens), contextClass(wj, promptTokens)
		if ci != cj {
			return ci < cj
		}
		if ci == 1 || wi == wj {
			return false
		}
		if ci == 2 {
			return wi > wj
		}
		return wi < wj
	})
	return out
}

func estimatePromptTokens(body []byte) int {
	if len(body) == 0 {
		return 0
	}
	n := len(body) / 4
	if n < 1 {
		return 1
	}
	return n
}

func rankComboByStrategy(h *ChatHandler, strategy string, models []string, comboName string, promptTokens int) []string {
	if len(models) == 0 {
		return nil
	}
	switch strategy {
	case "fallback", "priority", "":
		return stableComboOrder(models)
	case "random":
		out := dedupeComboEntries(models)
		h.shuffleComboEntries(out)
		return out
	case "strict-random":
		out := stableComboOrder(models)
		h.shuffleComboEntries(out)
		return out
	case "least-used":
		return rankComboLeastUsed(models, h.comboLoadSnapshot(comboName, models))
	case "p2c":
		first, second := h.sampleComboPair(len(models))
		return rankComboP2C(models, h.comboLoadSnapshot(comboName, models), first, second)
	case "lkgp":
		return rankComboLKGP(models, h.comboLastGood(comboName))
	case "context-optimized":
		return rankComboContextOptimized(models, promptTokens)
	default:
		return stableComboOrder(models)
	}
}

// entryContextWindowForPrompt is exposed for tests to avoid depending on the
// live catalog for every assertion.
func entryContextWindowForPrompt(provider, model string) int {
	cw, _ := providers.GetModelTokenLimitsFor(provider, model)
	return cw
}
