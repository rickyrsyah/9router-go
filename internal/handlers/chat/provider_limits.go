package chat

import (
	json "encoding/json/v2"
	"time"

	"9router/proxy/internal/middleware"
	"9router/proxy/internal/providers"
)

// providerLimitConfig is the effective provider-wide budget. Zero means that
// dimension is unlimited.
type providerLimitConfig struct {
	rpm    int
	rpd    int
	tokens int
}

func (h *ChatHandler) getProviderLimiter() *middleware.KeyRateLimiter {
	h.providerLimiterOnce.Do(func() {
		h.providerLimiter = middleware.NewKeyRateLimiter()
	})
	return h.providerLimiter
}

// providerLimitKey normalises aliases so every spelling of a provider shares
// one bucket. Compatible nodes keep their own id because ResolveAlias leaves an
// unknown id unchanged.
func providerLimitKey(provider string) string {
	if key := providers.ResolveAlias(provider); key != "" {
		return key
	}
	return provider
}

// providerLimitConfig resolves the operator's limits. The exact provider id
// wins, then the canonical alias and its registered aliases, so a request that
// names "ag" still sees limits stored under "antigravity".
func (h *ChatHandler) providerLimitConfig(provider string) providerLimitConfig {
	if h.Repo == nil || provider == "" {
		return providerLimitConfig{}
	}
	settings, err := h.Repo.GetSettings()
	if err != nil || settings == nil || len(settings.ProviderStrategies) == 0 {
		return providerLimitConfig{}
	}
	keys := []string{provider}
	if canonical := providers.ResolveAlias(provider); canonical != provider {
		keys = append(keys, canonical)
	}
	keys = append(keys, providers.AliasesFor(provider)...)
	keys = append(keys, providers.AliasesFor(providers.ResolveAlias(provider))...)
	for _, key := range keys {
		strat, ok := settings.ProviderStrategies[key]
		if !ok {
			continue
		}
		return providerLimitConfig{
			rpm:    strat.MaxRpm,
			rpd:    strat.MaxRpd,
			tokens: strat.MaxTokensPerDay,
		}
	}
	return providerLimitConfig{}
}

// CheckProviderLimit reports whether the provider may serve another request.
// Unset or zero limits return allowed without creating a limiter bucket.
func (h *ChatHandler) CheckProviderLimit(provider string) (allowed bool, reason string, retryAfterSec int) {
	limits := h.providerLimitConfig(provider)
	if limits.rpm <= 0 && limits.rpd <= 0 && limits.tokens <= 0 {
		return true, "", 0
	}
	return h.getProviderLimiter().AllowSubject(
		providerLimitKey(provider), limits.rpm, limits.rpd, limits.tokens, time.Now(), "Provider",
	)
}

// providerLimitError converts a denial into an upstream-shaped 429. SkipLock
// keeps the selected account healthy because the budget belongs to the
// provider, not to that account.
func (h *ChatHandler) providerLimitError(provider string) *upstreamError {
	allowed, reason, retryAfter := h.CheckProviderLimit(provider)
	if allowed {
		return nil
	}
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": reason,
			"type":    "rate_limit_error",
			"code":    "provider_rate_limit",
		},
	})
	return &upstreamError{
		StatusCode: 429,
		Body:       body,
		RetryAfter: retryAfter,
		SkipLock:   true,
	}
}

// ChargeProviderTokens records completed usage only while a positive token
// budget is configured. An unlimited provider must not accumulate counters.
func (h *ChatHandler) ChargeProviderTokens(provider string, tokens int, now time.Time) {
	if tokens <= 0 || h.providerLimitConfig(provider).tokens <= 0 {
		return
	}
	h.getProviderLimiter().ChargeTokens(providerLimitKey(provider), tokens, now)
}
