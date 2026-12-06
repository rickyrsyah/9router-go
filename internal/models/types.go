package models

import (
	"strings"
	"time"
)

// Meta represents a key-value meta record.
type Meta struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Setting represents a single settings record.
type Setting struct {
	ID   int    `json:"id"`
	Data string `json:"data"` // JSON string representation of the settings data
}

// ProviderConnection represents an upstream provider connection.
type ProviderConnection struct {
	ID        string  `json:"id"`
	Provider  string  `json:"provider"`
	AuthType  string  `json:"authType"`
	Name      *string `json:"name,omitempty"`
	Email     *string `json:"email,omitempty"`
	Priority  *int    `json:"priority,omitempty"`
	IsActive  int     `json:"isActive"` // 0 or 1
	Data      string  `json:"data"`     // JSON string representing additional provider config
	CreatedAt string  `json:"createdAt"`
	UpdatedAt string  `json:"updatedAt"`
	// LastUsedAt and ConsecutiveUseCount drive account round-robin: the least
	// recently used connection is picked next, and one account serves
	// StickyRoundRobinLimit requests before the rotation advances. Persisted so
	// the rotation stays fair across restarts.
	LastUsedAt          string `json:"lastUsedAt,omitempty"`
	ConsecutiveUseCount int    `json:"consecutiveUseCount,omitempty"`
	// LatencyMs is the exponentially weighted mean of the time it takes this
	// account to start answering (TTFT when streaming), in milliseconds. It is
	// what the "fastest" account strategy sorts by; 0 means never measured.
	LatencyMs int64 `json:"latencyMs,omitempty"`
}

// ProviderNode represents a deployment node / executor config.
type ProviderNode struct {
	ID        string  `json:"id"`
	Type      *string `json:"type,omitempty"`
	Name      *string `json:"name,omitempty"`
	Data      string  `json:"data"` // JSON string representing node details
	CreatedAt string  `json:"createdAt"`
	UpdatedAt string  `json:"updatedAt"`
}

// ProxyPool represents a pool of proxies.
type ProxyPool struct {
	ID         string  `json:"id"`
	IsActive   int     `json:"isActive"` // 0 or 1
	TestStatus *string `json:"testStatus,omitempty"`
	Data       string  `json:"data"` // JSON string representing proxy credentials and checks
	CreatedAt  string  `json:"createdAt"`
	UpdatedAt  string  `json:"updatedAt"`
}

// APIKey represents a client-facing authorization key.
//
// The allowed* fields are a per-key access-control list. Semantics:
//
//	nil  → everything is allowed (the default, and how a pre-ACL row reads)
//	[]   → nothing is allowed
//	[x]  → only x
//
// They are stored as JSON arrays in TEXT columns, so an empty (or legacy NULL)
// column decodes to nil.
type APIKey struct {
	ID        string  `json:"id"`
	Key       string  `json:"key"`
	Name      *string `json:"name,omitempty"`
	MachineID *string `json:"machineId,omitempty"`
	IsActive  int     `json:"isActive"` // 0 or 1
	CreatedAt string  `json:"createdAt"`

	AllowedProviders []string `json:"allowedProviders,omitempty"`
	AllowedCombos    []string `json:"allowedCombos,omitempty"`
	AllowedKinds     []string `json:"allowedKinds,omitempty"`
	AllowedModels    []string `json:"allowedModels,omitempty"`

	// Optional expiration (RFC3339 UTC) and per-key request rate limits.
	// Nil/empty or <= 0 means unrestricted.
	ExpiresAt *string `json:"expiresAt,omitempty"`
	MaxRpm    *int    `json:"maxRpm,omitempty"`
	MaxRpd    *int    `json:"maxRpd,omitempty"`
	// MaxTokensPerDay caps completed prompt+completion tokens per UTC day.
	MaxTokensPerDay *int `json:"maxTokensPerDay,omitempty"`
}

// IsExpired reports whether this key has a configured ExpiresAt timestamp in
// the past relative to now. A nil/empty or unparseable timestamp does not
// expire the key.
func (k *APIKey) IsExpired(now time.Time) bool {
	if k == nil || k.ExpiresAt == nil {
		return false
	}
	raw := strings.TrimSpace(*k.ExpiresAt)
	if raw == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			return false
		}
	}
	return now.After(t)
}

// IsProviderAllowed reports whether this key may use the given provider.
// A nil list allows everything; an empty list allows nothing.
func (k *APIKey) IsProviderAllowed(provider string) bool {
	return aclAllows(k.AllowedProviders, provider)
}

// IsComboAllowed reports whether this key may use the given combo. A
// "combo/<name>" prefix is accepted and stripped, matching the model id shape.
func (k *APIKey) IsComboAllowed(combo string) bool {
	name := strings.TrimPrefix(combo, "combo/")
	return aclAllows(k.AllowedCombos, name)
}

// IsKindAllowed reports whether this key may issue the given request kind
// ("llm", "embedding", "image", "tts", "stt", "web").
func (k *APIKey) IsKindAllowed(kind string) bool {
	return aclAllows(k.AllowedKinds, kind)
}

// IsModelAllowed reports whether this key may use the given model.
// Candidates are checked in order: exact model id as stored/resolved,
// and any alternate form the caller provides. A nil list allows everything;
// an empty list allows nothing.
func (k *APIKey) IsModelAllowed(candidates ...string) bool {
	if k.AllowedModels == nil {
		return true
	}
	if len(k.AllowedModels) == 0 {
		return false
	}
	for _, want := range candidates {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		for _, a := range k.AllowedModels {
			if strings.EqualFold(strings.TrimSpace(a), want) {
				return true
			}
		}
	}
	return false
}

// aclAllows applies the shared nil/empty/specific semantics. nil means the list
// was never configured, which must keep working exactly as before.
func aclAllows(allowed []string, want string) bool {
	if allowed == nil {
		return true
	}
	for _, a := range allowed {
		if a == want {
			return true
		}
	}
	return false
}

// Combo represents a multi-model routing combinated alias.
type Combo struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Kind      *string `json:"kind,omitempty"`
	Models    string  `json:"models"`   // JSON string representing model selection details
	Strategy  string  `json:"strategy"` // routing strategy: fallback, priority, round-robin, capacity, random, strict-random, least-used, p2c, lkgp, context-optimized, fusion
	CreatedAt string  `json:"createdAt"`
	UpdatedAt string  `json:"updatedAt"`
}

// KV represents a scoped key-value store entry.
type KV struct {
	Scope string `json:"scope"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

// UsageHistory represents logged usage metrics for a request.
type UsageHistory struct {
	ID               int64   `json:"id"`
	Timestamp        string  `json:"timestamp"`
	Provider         *string `json:"provider,omitempty"`
	Model            *string `json:"model,omitempty"`
	ConnectionID     *string `json:"connectionId,omitempty"`
	APIKey           *string `json:"apiKey,omitempty"`
	Endpoint         *string `json:"endpoint,omitempty"`
	PromptTokens     int     `json:"promptTokens"`
	CompletionTokens int     `json:"completionTokens"`
	Cost             float64 `json:"cost"`
	Status           *string `json:"status,omitempty"`
	Tokens           *string `json:"tokens,omitempty"` // JSON metadata on pricing / raw details
	Meta             *string `json:"meta,omitempty"`   // Extra metadata JSON
}

// UsageDaily represents aggregated usage per day.
type UsageDaily struct {
	DateKey string `json:"dateKey"`
	Data    string `json:"data"` // JSON string representing daily stats details
}

// RequestDetail represents the cached payload/response logs of requests.
type RequestDetail struct {
	ID           string  `json:"id"`
	Timestamp    string  `json:"timestamp"`
	Provider     *string `json:"provider,omitempty"`
	Model        *string `json:"model,omitempty"`
	ConnectionID *string `json:"connectionId,omitempty"`
	Status       *string `json:"status,omitempty"`
	Data         string  `json:"data"` // JSON representation of request/response payload
}
