package dashboard

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"9router/proxy/internal/handlers/chat"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/providers"
)

// providerLimitsResponse is the payload of GET /api/dashboard/providers/{id}/limits.
// `limits` carries the configured budgets, `usage` the live in-memory counters,
// and `percent` each dimension's used/limit ratio clamped to 0..100 — nil for a
// dimension with no limit, because "0%" under an unlimited bar is a lie the
// operator would act on.
type providerLimitsResponse struct {
	Provider string                 `json:"provider"`
	Limits   providerLimitsConfig   `json:"limits"`
	Usage    providerLimitsUsage    `json:"usage"`
	Percent  *providerLimitsPercent `json:"percent"`
	ResetAt  string                 `json:"resetAt"`
	// Live is false when the dashboard was not wired to the serving chat
	// handler: the limits still render, but the usage numbers are zeros rather
	// than the operator's real traffic, and the UI says so instead of showing
	// a silently empty day.
	Live bool `json:"live"`
}

type providerLimitsConfig struct {
	MaxRpm          int `json:"maxRpm"`
	MaxRpd          int `json:"maxRpd"`
	MaxTokensPerDay int `json:"maxTokensPerDay"`
}

type providerLimitsUsage struct {
	Rpm         int `json:"rpm"`
	Rpd         int `json:"rpd"`
	TokensToday int `json:"tokensToday"`
}

type providerLimitsPercent struct {
	Rpm         *float64 `json:"rpm"`
	Rpd         *float64 `json:"rpd"`
	TokensToday *float64 `json:"tokensToday"`
}

// limitPercent returns used/limit as a percentage clamped to [0,100], or nil
// when the limit is unlimited (<= 0): there is no proportion to draw.
func limitPercent(used, limit int) *float64 {
	if limit <= 0 {
		return nil
	}
	pct := float64(used) / float64(limit) * 100
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return &pct
}

// nextUTCMidnight returns the next UTC-day boundary after now, the moment the
// RPD and token counters reset.
func nextUTCMidnight(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
}

// HandleProviderLimits reports a provider's configured RPM/RPD/token budgets
// and the live counters, so the Provider Limits tab can draw "used / limit"
// with a percentage instead of asking the operator to keep both in their head.
// Aliases resolve the same way the enforcement path does.
func (h *Handler) HandleProviderLimits(w http.ResponseWriter, r *http.Request) {
	raw := chi.URLParam(r, "id")
	if raw == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "provider id is required")
		return
	}
	provider := providers.ResolveAlias(raw)

	var snap chat.ProviderLimitSnapshot
	if h.chatH != nil {
		snap = h.chatH.ProviderLimitSnapshot(provider)
	}

	now := time.Now()
	resp := providerLimitsResponse{
		Provider: provider,
		Limits: providerLimitsConfig{
			MaxRpm:          snap.MaxRpm,
			MaxRpd:          snap.MaxRpd,
			MaxTokensPerDay: snap.MaxTokensPerDay,
		},
		Usage: providerLimitsUsage{
			Rpm:         snap.RPM,
			Rpd:         snap.RPD,
			TokensToday: snap.TokensToday,
		},
		Percent: &providerLimitsPercent{
			Rpm:         limitPercent(snap.RPM, snap.MaxRpm),
			Rpd:         limitPercent(snap.RPD, snap.MaxRpd),
			TokensToday: limitPercent(snap.TokensToday, snap.MaxTokensPerDay),
		},
		ResetAt: nextUTCMidnight(now).Format(time.RFC3339),
		Live:    h.chatH != nil,
	}
	handlerutil.WriteJSON(w, http.StatusOK, resp)
}
