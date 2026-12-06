package chat

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/log"
	"9router/proxy/internal/models"
	"9router/proxy/internal/promptcache"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/tokensaver"
	"9router/proxy/internal/translator"
	"9router/proxy/internal/updater"
)

// HandleChatCompletions handles POST /v1/chat/completions (OpenAI format requests).
func (h *ChatHandler) HandleChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		// Reading the body fails for reasons that are not the caller's fault as
		// often as not: a client that hung up mid-upload, a truncated connection,
		// a request over MaxBytesReader's limit. Reporting 400 "invalid request"
		// sent every one of those down the same blind alley, so the cause is
		// reported instead, along with how much arrived before it stopped.
		log.Warn("chat", "failed to read request body", "error", err, "bytes_read", len(body), "path", r.URL.Path)
		if errors.Is(err, http.ErrBodyReadAfterClose) || errors.Is(err, io.ErrUnexpectedEOF) {
			handlerutil.WriteJSONError(w, http.StatusBadRequest, "request body was truncated")
			return
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			handlerutil.WriteJSONError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("request body exceeds the %d byte limit", maxErr.Limit))
			return
		}
		handlerutil.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("failed to read request body: %v", err))
		return
	}
	defer r.Body.Close()

	var reqBody struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &reqBody); err != nil {
		// The decoder names the offending offset and field, which is the most
		// useful thing either the caller or the log can have. Returning a bare
		// "invalid JSON body" threw that away on both sides.
		log.Warn("chat", "invalid JSON body", "error", err, "bytes", len(body))
		handlerutil.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}

	if reqBody.Model == "" {
		log.Warn("chat", "request has no model", "bytes", len(body))
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing model: the request must name the model to use")
		return
	}

	// Bypass synthetic requests (Claude Code naming, warmup, keepalive)
	if handleBypassRequest(w, body, reqBody.Model, reqBody.Stream) {
		return
	}

	modelInfo, err := h.resolveModel(reqBody.Model)
	if err != nil {
		// The status alone is not enough to act on: a rejected model name and a
		// malformed request both surface as 400. Naming the model and the reason
		// is what makes the log usable.
		log.Warn("chat", "model resolution failed", "model", reqBody.Model, "error", err)
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Authorise before any upstream work: a key restricted away from this
	// provider/combo/kind must not reach the network.
	if enforceModelACL(w, r, modelInfo, reqBody.Model, "llm") {
		return
	}

	sessID := handlerutil.ExtractSessionID(r)
	// DIAG: header dan identitas apa yang dikirim klien untuk request ini.
	{
		hdrs := map[string]string{}
		for _, k := range []string{"x-session-id", "session-id", "session_id",
			"x-claude-code-session-id", "x-amp-thread-id", "user-agent",
			"x-title", "x-stainless-package-version", "anthropic-beta"} {
			if v := r.Header.Get(k); v != "" {
				hdrs[k] = v
			}
		}
		log.Warn("client-diag", "inbound",
			"model", reqBody.Model,
			"resolved", modelInfo.Model,
			"provider", modelInfo.Provider,
			"session_id", sessID,
			"stream", reqBody.Stream,
			"headers", fmt.Sprintf("%v", hdrs))
	}
	ctx := handlerutil.WithSessionID(r.Context(), sessID)
	// Per-request token-saver opt-out, decided once at the HTTP boundary so the
	// decision travels with the request instead of being re-read per stage.
	ctx = tokensaver.WithBypass(ctx, r.Header.Get(tokensaver.BypassHeader))

	if len(modelInfo.ComboModels) > 0 {
		if modelInfo.Strategy == "fusion" {
			h.handleFusion(ctx, w, body, modelInfo.ComboModels, modelInfo.Strategy, reqBody.Stream, false, reqBody.Model, modelInfo.StickyLimit)
			return
		}
		h.handleComboFallback(ctx, w, body, modelInfo.ComboModels, modelInfo.Strategy, reqBody.Stream, false, reqBody.Model, modelInfo.StickyLimit)
		return
	}

	h.handleSingleModel(ctx, w, body, modelInfo, reqBody.Stream, false, noCacheRequested(r.Header))
}

// handleSingleModel resolves a single ModelInfo and forwards the request upstream.
func (h *ChatHandler) handleSingleModel(ctx context.Context, w http.ResponseWriter, body []byte, modelInfo *ModelInfo, isStream bool, translateResponse bool, noCache bool) {
	var upstreamBody map[string]any
	if err := json.Unmarshal(body, &upstreamBody); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to parse request body")
		return
	}
	// The client's model id — the one /v1/models lists and the jailbreak
	// toggle is keyed on — before the upstream model replaces it.
	requestedModel, _ := upstreamBody["model"].(string)
	upstreamBody["model"] = modelInfo.Model
	repairToolCallIDsInMap(upstreamBody)
	ctx = h.applyJailbreak(ctx, upstreamBody, requestedModel)
	upstreamJSON, err := json.Marshal(upstreamBody, json.Deterministic(true))
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to marshal upstream request")
		return
	}

	// 1. Check prompt cache. A caller that sent NoCacheHeader (the dashboard
	// model test) skips both the read and the write: replaying a cached probe
	// would report a few-ms latency that never touched the upstream.
	var out http.ResponseWriter = w
	if !noCache {
		if h.tryServeFromCache(w, modelInfo.Model, upstreamJSON, isStream) {
			return
		}

		// 2. Intercept response to populate cache on success
		hash, _ := promptcache.HashRequest(modelInfo.Model, upstreamJSON)
		cw := newCachingResponseWriter(w, modelInfo.Model, hash, h.PromptCache, isStream)
		defer cw.Finalize()
		out = cw
	}

	commWriter := newCommittedResponseWriter(out)

	result := h.handleAccountFallback(ctx, commWriter, modelInfo.Provider, modelInfo.Model, modelInfo.ConnectionID, upstreamJSON, isStream, translateResponse, "/v1/chat/completions")
	if result != nil {
		if commWriter.IsCommitted() {
			log.Error("chat", "upstream error after headers committed", "error", result)
			return
		}
		var ue *upstreamError
		if errors.As(result, &ue) {
			commWriter.Header().Set("Content-Type", "application/json")
			if ue.RetryAfter > 0 {
				commWriter.Header().Set("Retry-After", strconv.Itoa(ue.RetryAfter))
			}
			commWriter.WriteHeader(ue.StatusCode)
			commWriter.Write(ue.Body)
			return
		}
		handlerutil.WriteJSONError(commWriter, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", result))
	}
}

// HandleMessages handles POST /v1/messages (Claude format requests).
func (h *ChatHandler) HandleMessages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		log.Warn("chat", "failed to read request body", "error", err, "bytes_read", len(body), "path", r.URL.Path)
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			handlerutil.WriteJSONError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("request body exceeds the %d byte limit", maxErr.Limit))
			return
		}
		handlerutil.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("failed to read request body: %v", err))
		return
	}
	defer r.Body.Close()

	var reqBody struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &reqBody); err != nil {
		log.Warn("chat", "invalid JSON body", "error", err, "bytes", len(body))
		handlerutil.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}

	if reqBody.Model == "" {
		log.Warn("chat", "request has no model", "bytes", len(body))
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing model: the request must name the model to use")
		return
	}

	modelInfo, err := h.resolveModel(reqBody.Model)
	if err != nil {
		log.Warn("chat", "model resolution failed", "model", reqBody.Model, "error", err)
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Authorise before any upstream work: a key restricted away from this
	// provider/combo/kind must not reach the network.
	if enforceModelACL(w, r, modelInfo, reqBody.Model, "llm") {
		return
	}

	translateResponse := true
	var workingBody map[string]any
	if modelInfo.Provider == "claude" || modelInfo.Provider == "anthropic" {
		translateResponse = false
		body = translator.SanitizeClaudePassthrough(body)
		if modelInfo.Provider == "minimax" || modelInfo.Provider == "minimax-cn" {
			body = translator.DefaultClaudeToolType(body)
		}
		body = translator.AnchorClaudeCache(body)
		if err := json.Unmarshal(body, &workingBody); err != nil {
			handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	} else {
		openaiBody, err := translator.TranslateClaudeToOpenAI(body)
		if err != nil {
			log.Error("chat", "translate failed", "error", err)
			handlerutil.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("translation error: %v", err))
			return
		}
		if err := json.Unmarshal(openaiBody, &workingBody); err != nil {
			log.Error("chat", "parse translated failed", "error", err)
			handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to parse translated request")
			return
		}
	}
	workingBody["stream"] = reqBody.Stream
	ctx := handlerutil.WithSessionID(r.Context(), handlerutil.ExtractSessionID(r))
	// Per-request token-saver opt-out, decided once at the HTTP boundary.
	ctx = tokensaver.WithBypass(ctx, r.Header.Get(tokensaver.BypassHeader))
	// Store requested model for streaming echo (PR #3693) and for [1m] marker handling
	ctx = translator.WithRequestedModel(ctx, stripModelContextMarker(reqBody.Model))

	if len(modelInfo.ComboModels) > 0 {
		if modelInfo.Strategy == "fusion" {
			bodyJSON, err := json.Marshal(workingBody, json.Deterministic(true))
			if err != nil {
				handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to marshal request body")
				return
			}
			h.handleFusion(ctx, w, bodyJSON, modelInfo.ComboModels, modelInfo.Strategy, reqBody.Stream, translateResponse, reqBody.Model, modelInfo.StickyLimit)
			return
		}
		h.handleMessagesComboFallback(ctx, w, workingBody, modelInfo.ComboModels, modelInfo.Strategy, reqBody.Stream, reqBody.Model, modelInfo.StickyLimit)
		return
	}

	h.handleMessagesSingleModel(ctx, w, workingBody, modelInfo, reqBody.Stream, translateResponse, noCacheRequested(r.Header))
}

// handleMessagesSingleModel forwards a translated Claude request for a single model.
func (h *ChatHandler) handleMessagesSingleModel(ctx context.Context, w http.ResponseWriter, translatedReq map[string]any, modelInfo *ModelInfo, isStream bool, translateResponse bool, noCache bool) {
	requestedModel, _ := translatedReq["model"].(string)
	translatedReq["model"] = modelInfo.Model
	ctx = h.applyJailbreak(ctx, translatedReq, requestedModel)
	finalBody, err := json.Marshal(translatedReq, json.Deterministic(true))
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to marshal translated request")
		return
	}

	// 1. Check prompt cache (skipped for no-cache callers, see handleSingleModel)
	var out http.ResponseWriter = w
	if !noCache {
		if h.tryServeFromCache(w, modelInfo.Model, finalBody, isStream) {
			return
		}

		// 2. Intercept response to populate cache on success
		hash, _ := promptcache.HashRequest(modelInfo.Model, finalBody)
		cw := newCachingResponseWriter(w, modelInfo.Model, hash, h.PromptCache, isStream)
		defer cw.Finalize()
		out = cw
	}

	commWriter := newCommittedResponseWriter(out)

	result := h.handleAccountFallback(ctx, commWriter, modelInfo.Provider, modelInfo.Model, modelInfo.ConnectionID, finalBody, isStream, translateResponse, "/v1/v1/messages")
	if result != nil {
		if commWriter.IsCommitted() {
			log.Error("chat", "upstream error after headers committed", "error", result)
			return
		}
		var ue *upstreamError
		if errors.As(result, &ue) {
			commWriter.Header().Set("Content-Type", "application/json")
			if ue.RetryAfter > 0 {
				commWriter.Header().Set("Retry-After", strconv.Itoa(ue.RetryAfter))
			}
			commWriter.WriteHeader(ue.StatusCode)
			commWriter.Write(ue.Body)
			return
		}
		handlerutil.WriteJSONError(commWriter, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", result))
	}
}

// HandleHealth responds with a simple health check status.
func (h *ChatHandler) HandleHealth(w http.ResponseWriter, r *http.Request) {
	handlerutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// HandleVersion responds with the proxy version details and update status.
func (h *ChatHandler) HandleVersion(w http.ResponseWriter, r *http.Request) {
	info := updater.GetCachedInfo()
	handlerutil.WriteJSON(w, http.StatusOK, info)
}

// HandleVersionStatus responds with the full updater engine status and auto-update configuration.
func (h *ChatHandler) HandleVersionStatus(w http.ResponseWriter, r *http.Request) {
	status := updater.GetStatus()
	handlerutil.WriteJSON(w, http.StatusOK, status)
}

// HandleToggleAutoUpdate enables or disables automatic updates in settings and runtime.
func (h *ChatHandler) HandleToggleAutoUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	updater.SetAutoUpdate(body.Enabled)
	if h.Repo != nil {
		_ = h.Repo.SetAutoUpdate(body.Enabled)
	}

	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"success":           true,
		"autoUpdateEnabled": body.Enabled,
	})
}

// HandleCheckUpdate fetches fresh update info from remote release server.
func (h *ChatHandler) HandleCheckUpdate(w http.ResponseWriter, r *http.Request) {
	info, err := updater.CheckUpdate(r.Context())
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("check update failed: %v", err))
		return
	}
	handlerutil.WriteJSON(w, http.StatusOK, info)
}

// HandleTriggerUpdate performs immediate self-updating if an update is available and restarts gracefully.
func (h *ChatHandler) HandleTriggerUpdate(w http.ResponseWriter, r *http.Request) {
	info, err := updater.CheckUpdate(r.Context())
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("check update failed: %v", err))
		return
	}
	if !info.HasUpdate {
		handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
			"status":  "up_to_date",
			"message": "9router-go is already on the latest version",
			"version": info.CurrentVersion,
		})
		return
	}
	if err := updater.PerformSelfUpdate(info.DownloadURL, info.SHA256); err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("self-update failed: %v", err))
		return
	}

	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"status":  "updated",
		"message": "Update installed successfully. Process is restarting...",
		"version": info.LatestVersion,
	})

	// Schedule process restart shortly after HTTP response is flushed
	go func() {
		time.Sleep(1 * time.Second)
		updater.RestartSelf()
	}()
}

// ModelInfoObject represents a model entry in the /v1/models response.
type ModelInfoObject struct {
	ID                  string                        `json:"id"`
	Object              string                        `json:"object"`
	Created             int64                         `json:"created"`
	OwnedBy             string                        `json:"owned_by"`
	Capabilities        *providers.CapabilitiesDetail `json:"capabilities,omitempty"`
	ContextLength       int                           `json:"context_length,omitempty"`
	ContextWindow       int                           `json:"context_window,omitempty"`
	MaxCompletionTokens int                           `json:"max_completion_tokens,omitempty"`
}

func (h *ChatHandler) buildModelsList() []ModelInfoObject {
	var data []ModelInfoObject
	seen := make(map[string]bool)
	now := time.Now().Unix()

	// 1. Active provider connections (or static registry if no connections)
	var activeConnections []*models.ProviderConnection
	if h.Repo != nil {
		activeConnections, _ = h.Repo.GetProviderConnections("", true)
	}

	activeAliases := make(map[string]bool)
	disabledProviders := make(map[string]bool)
	if h.Repo != nil {
		if allConns, err := h.Repo.GetProviderConnections("", false); err == nil {
			for _, c := range allConns {
				if c.Provider != "" && c.IsActive == 0 {
					disabledProviders[c.Provider] = true
					if alias := providers.GetProviderAlias(c.Provider); alias != "" {
						disabledProviders[alias] = true
					}
				}
			}
		}
	}

	// hiddenModels holds every (providerKey|modelID) an operator removed from a
	// provider page. A removal must survive here, not just in the model cache,
	// because the list below is built from the static registry, customModels and
	// enabledModels as well. The table is tiny (operator removals only), so one
	// full load avoids a query per provider spelling.
	hiddenModels := map[string]bool{}
	if h.Repo != nil {
		if set, err := h.Repo.GetAllHiddenModels(); err == nil {
			hiddenModels = set
		}
	}
	// isHidden reports whether (provider, modelID) was explicitly removed. It
	// tests every provider spelling the caller passes so alias-vs-canonical
	// mismatches cannot leak the model back into the list.
	isHidden := func(providerKeys []string, modelID string) bool {
		if len(hiddenModels) == 0 {
			return false
		}
		for _, k := range providerKeys {
			if k == "" {
				continue
			}
			if hiddenModels[k+"|"+modelID] {
				return true
			}
		}
		return false
	}

	if len(activeConnections) > 0 {
		activeProviders := make(map[string]*models.ProviderConnection)
		for _, conn := range activeConnections {
			if conn.Provider != "" && activeProviders[conn.Provider] == nil {
				activeProviders[conn.Provider] = conn
			}
		}
		nodePrefixes := h.nodePrefixByID()
		for provID, conn := range activeProviders {
			outputAlias := provID
			var connData struct {
				Prefix               string   `json:"prefix"`
				EnabledModels        []string `json:"enabledModels"`
				ProviderSpecificData struct {
					Prefix        string   `json:"prefix"`
					EnabledModels []string `json:"enabledModels"`
				} `json:"providerSpecificData"`
			}
			if conn.Data != "" {
				_ = json.Unmarshal([]byte(conn.Data), &connData)
			}
			if connData.ProviderSpecificData.Prefix != "" {
				outputAlias = connData.ProviderSpecificData.Prefix
			} else if connData.Prefix != "" {
				outputAlias = connData.Prefix
			} else if pfx := nodePrefixes[provID]; pfx != "" {
				outputAlias = pfx
			} else if alias := providers.GetProviderAlias(provID); alias != "" {
				outputAlias = alias
			}

			activeAliases[provID] = true
			activeAliases[outputAlias] = true
			if canon := providers.ResolveAlias(outputAlias); canon != "" {
				activeAliases[canon] = true
			}

			modelList := connData.ProviderSpecificData.EnabledModels
			if len(modelList) == 0 {
				modelList = connData.EnabledModels
			}
			// Models imported through the dashboard ("Import from /models") land in
			// cachedProviderModels and used to be invisible here: the list fell
			// back to the static registry, so a provider whose live catalogue is
			// richer than the registry — Cloudflare Workers AI, 65 against 24 —
			// advertised only the registry subset even after a successful import.
			// Prefer the cache when it has rows for this provider.
			if len(modelList) == 0 {
				modelList = h.cachedModelIDs(provID, outputAlias)
			}
			// No registry fallback at all. Listing a model promises it can be
			// called, and the static registry is a hardcoded table that knows
			// nothing about this account: a live install with 12 connections
			// advertised 794 models, and most of the extras answered
			// model_not_supported (github/gpt-5.2 among them). A provider
			// contributes only what the operator actually imported or enabled.
			if len(modelList) == 0 {
				modelList = h.cachedModelIDs(provID, outputAlias)
			}
			cachedLimits := h.cachedModelLimits(provID, outputAlias)
			for _, mID := range modelList {
				// Honour an explicit operator removal before doing any work.
				// hiddenModelKeys fans out over every spelling (canonical id,
				// this render's alias, and the rest), because a row hidden while
				// another alias was primary would otherwise stay served — and
				// the model then 400s with "was removed from provider" even
				// though /v1/models lists it.
				if isHidden(h.hiddenModelKeys(provID), mID) {
					continue
				}
				fullID := outputAlias + "/" + mID
				if seen[fullID] {
					continue
				}
				seen[fullID] = true

				// The prefixed id goes first: an override is keyed by the prefix
				// the model id carries, which an opaque node id cannot match.
				ctxLen, maxOut := providers.GetModelTokenLimitsFor(provID, fullID)
				if ctxLen == 0 && maxOut == 0 {
					ctxLen, maxOut = providers.GetModelTokenLimitsFor(provID, mID)
				}
				// A number the upstream published beats the name-pattern guess,
				// but never an explicit override the operator pinned by hand.
				if lim, ok := cachedLimits[mID]; ok && !providers.HasCatalogLimitOverride(provID, fullID) {
					if lim[0] > 0 {
						ctxLen = lim[0]
					}
					if lim[1] > 0 {
						maxOut = lim[1]
					}
				}
				caps := providers.GetCapabilitiesDetailForModel(provID, mID)
				if ctxLen > 0 {
					caps.ContextWindow = ctxLen
					caps.ContextWindows = ctxLen
				} else if caps.ContextWindows > 0 {
					ctxLen = caps.ContextWindows
				}

				data = append(data, ModelInfoObject{
					ID:                  fullID,
					Object:              "model",
					Created:             now,
					OwnedBy:             outputAlias,
					Capabilities:        &caps,
					ContextLength:       ctxLen,
					ContextWindow:       ctxLen,
					MaxCompletionTokens: maxOut,
				})
			}
		}
	}

	// 1b. Keyless providers. A provider that authenticates with no user-supplied
	// credential owns no connection row, so the loop above never visits it and its
	// models were invisible in /v1/models — oc/* returned zero entries while the
	// very same model answered a chat request with HTTP 200, because the routing
	// alias lookup is independent of connections. NoAuthProviders() is the
	// registry's own list of keyless chat providers; reusing it keeps this list and
	// the providers grid from drifting apart.
	//
	// The branch deliberately does NOT require an existing connection. It used
	// to, and that made a brand-new install advertise zero models even after the
	// startup seeder filled the keyless catalogue: with no connections at all,
	// OpenCode Free was invisible in /v1/models while still answering chat
	// requests. What the guard was protecting against — the hardcoded registry
	// leaking in — cannot happen here, because the model list below comes from
	// the imported cache.
	if h.Repo != nil {
		connected := make(map[string]bool, len(activeConnections))
		for _, c := range activeConnections {
			connected[c.Provider] = true
			if a := providers.GetProviderAlias(c.Provider); a != "" {
				connected[a] = true
			}
		}
		for _, meta := range providers.NoAuthProviders() {
			provID := meta.ID
			canonical := providers.ResolveAlias(provID)
			if connected[provID] || connected[canonical] || connected[providers.GetProviderAlias(canonical)] {
				continue // already listed through its connection above
			}
			if disabledProviders[provID] || disabledProviders[canonical] {
				continue // the operator switched this provider off
			}
			outputAlias := providers.GetProviderAlias(provID)
			if outputAlias == "" {
				outputAlias = provID
			}

			modelList := h.cachedModelIDs(provID, outputAlias)
			cachedLimits := h.cachedModelLimits(provID, outputAlias)
			// Same rule as the connected-provider branch: no registry fallback, so
			// a keyless provider advertises only what was actually imported.
			for _, mID := range modelList {
				if isHidden([]string{provID, outputAlias, canonical}, mID) {
					continue
				}
				fullID := outputAlias + "/" + mID
				if seen[fullID] {
					continue
				}
				seen[fullID] = true

				// The prefixed id goes first: an override is keyed by the prefix
				// the model id carries, which an opaque node id cannot match.
				ctxLen, maxOut := providers.GetModelTokenLimitsFor(provID, fullID)
				if ctxLen == 0 && maxOut == 0 {
					ctxLen, maxOut = providers.GetModelTokenLimitsFor(provID, mID)
				}
				if lim, ok := cachedLimits[mID]; ok && !providers.HasCatalogLimitOverride(provID, fullID) {
					if lim[0] > 0 {
						ctxLen = lim[0]
					}
					if lim[1] > 0 {
						maxOut = lim[1]
					}
				}
				caps := providers.GetCapabilitiesDetailForModel(provID, mID)
				if ctxLen > 0 {
					caps.ContextWindow = ctxLen
					caps.ContextWindows = ctxLen
				} else if caps.ContextWindows > 0 {
					ctxLen = caps.ContextWindows
				}
				data = append(data, ModelInfoObject{
					ID:                  fullID,
					Object:              "model",
					Created:             now,
					OwnedBy:             outputAlias,
					Capabilities:        &caps,
					ContextLength:       ctxLen,
					ContextWindow:       ctxLen,
					MaxCompletionTokens: maxOut,
				})
			}
		}
	} else if h.Repo == nil || len(activeConnections) == 0 {
		// No connections: list nothing. This branch used to dump the entire
		// static registry (every provider in ProviderModels), which is how an
		// install with zero imports still advertised hundreds of ids the
		// operator never configured. Combos and aliases are added above and
		// remain visible; provider models require a connection plus an import.
	}

	// 2. Model Aliases
	if h.Repo != nil {
		if aliases, err := h.Repo.GetModelAliases(); err == nil {
			for alias := range aliases {
				if seen[alias] {
					continue
				}
				seen[alias] = true
				ctxLen, maxOut := providers.GetModelTokenLimitsFor("", alias)
				caps := providers.GetCapabilitiesDetailForModel("", alias)
				if caps.ContextWindows > 0 && ctxLen == 0 {
					ctxLen = caps.ContextWindows
				}
				data = append(data, ModelInfoObject{
					ID:                  alias,
					Object:              "model",
					Created:             now,
					OwnedBy:             "system",
					Capabilities:        &caps,
					ContextLength:       ctxLen,
					ContextWindow:       ctxLen,
					MaxCompletionTokens: maxOut,
				})
			}
		}
	}

	// comboIDs marks the entries contributed by the Combos source, so the final
	// ordering can put them first. Recording the names here rather than inferring
	// them from the payload keeps the response shape untouched — OwnedBy is
	// "system" for model aliases too, so it cannot distinguish the two.
	comboIDs := make(map[string]bool)

	// 3. Combos
	if h.Repo != nil {
		if combos, err := h.Repo.GetCombos(); err == nil {
			for _, c := range combos {
				if seen[c.Name] {
					continue
				}
				seen[c.Name] = true
				comboIDs[c.Name] = true
				ctxLen, maxOut := h.comboTokenLimits(c)
				caps := providers.GetCapabilitiesDetailForModel("combo", c.Name)
				if caps.ContextWindows > 0 && ctxLen == 0 {
					ctxLen = caps.ContextWindows
				}
				data = append(data, ModelInfoObject{
					ID:                  c.Name,
					Object:              "model",
					Created:             now,
					OwnedBy:             "system",
					Capabilities:        &caps,
					ContextLength:       ctxLen,
					ContextWindow:       ctxLen,
					MaxCompletionTokens: maxOut,
				})
			}
		}
	}

	// 4. Custom Models
	if h.Repo != nil {
		prefixMap, _ := h.Repo.GetProviderNodePrefixMap()
		// aliveAliases is the set of provider keys a request could actually
		// reach. A custom model outside it is an orphan: its node was deleted
		// upstream and only its customModels rows survived. Listing those floods
		// clients with dead ids (a restored backup carried 1504 of them), so they
		// are skipped the same way upstream only exports routes that exist.
		aliveAliases := h.aliveAliases()
		if customs, err := h.Repo.GetCustomModels(); err == nil {
			limitsByKey := make(map[string]map[string][2]int)
			for _, cm := range customs {
				if !aliveAliases[cm.ProviderAlias] {
					continue
				}
				prefix := cm.ProviderAlias
				if mapped, ok := prefixMap[cm.ProviderAlias]; ok && mapped != "" {
					prefix = mapped
				}
				// Skip custom models belonging to explicitly deactivated provider connections
				if disabledProviders[cm.ProviderAlias] || disabledProviders[prefix] {
					continue
				}
				// Skip models an operator explicitly removed from the provider page.
				if isHidden([]string{cm.ProviderAlias, prefix}, cm.ID) {
					continue
				}
				fullModel := prefix + "/" + cm.ID
				if seen[fullModel] {
					continue
				}
				seen[fullModel] = true

				ctxLen, maxOut := providers.GetModelTokenLimitsFor(prefix, fullModel)
				if ctxLen == 0 && maxOut == 0 {
					ctxLen, maxOut = providers.GetModelTokenLimitsFor(prefix, cm.ID)
				}
				limKey := cm.ProviderAlias
				cachedLimits, cached := limitsByKey[limKey]
				if !cached {
					cachedLimits = h.cachedModelLimits(limKey, prefix)
					limitsByKey[limKey] = cachedLimits
				}
				// Same precedence as the connection branches: an upstream-published
				// number beats the family guess, an explicit override beats both.
				if lim, ok := cachedLimits[cm.ID]; ok && !providers.HasCatalogLimitOverride(prefix, fullModel) {
					if lim[0] > 0 {
						ctxLen = lim[0]
					}
					if lim[1] > 0 {
						maxOut = lim[1]
					}
				}
				if len(cm.Caps) > 0 {
					var caps providers.Capabilities
					if cm.Caps["vision"] {
						caps.Vision = true
					}
					if cm.Caps["reasoning"] {
						caps.Reasoning = true
					}
					if cm.Caps["search"] {
						caps.Search = true
					}
					if cm.Caps["tools"] {
						caps.Tools = true
					}
					if cm.Caps["image"] || cm.Caps["imageOutput"] {
						caps.ImageOutput = true
					}
					if cm.Caps["audio"] {
						caps.AudioInput = true
					}
					providers.SetCustomModelCaps(prefix, cm.ID, caps)
					if prefix != cm.ProviderAlias {
						providers.SetCustomModelCaps(cm.ProviderAlias, cm.ID, caps)
					}
				}
				caps := providers.GetCapabilitiesDetailForModel(prefix, cm.ID)
				if caps.ContextWindows > 0 && ctxLen == 0 {
					ctxLen = caps.ContextWindows
				}
				data = append(data, ModelInfoObject{
					ID:                  fullModel,
					Object:              "model",
					Created:             now,
					OwnedBy:             prefix,
					Capabilities:        &caps,
					ContextLength:       ctxLen,
					ContextWindow:       ctxLen,
					MaxCompletionTokens: maxOut,
				})
			}
		}
	}

	if data == nil {
		data = []ModelInfoObject{}
	}

	// Order the list instead of leaving it in map-iteration order. Go randomises
	// map ranges deliberately, so the list reshuffled on every call: three
	// consecutive requests returned three different orderings, which made a
	// client's model dropdown jump and two captures impossible to diff.
	//
	// Combos lead because they are the operator's own named routes and are looked
	// up by name; everything else is bulk and reads better alphabetically.
	sort.SliceStable(data, func(i, j int) bool {
		aCombo, bCombo := comboIDs[data[i].ID], comboIDs[data[j].ID]
		if aCombo != bCombo {
			return aCombo
		}
		return data[i].ID < data[j].ID
	})

	return data
}

// HandleModels responds with the list of available model identifiers.
func (h *ChatHandler) HandleModels(w http.ResponseWriter, r *http.Request) {
	data := h.buildModelsList()
	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
		"models": data,
	})
}

// parseNodePrefix extracts the configured model prefix from a providerNode's
// data JSON ("prefix":"atri"). Returns "" when absent or unparseable; callers
// then fall back to the node id, matching upstream.
func parseNodePrefix(rawData string) string {
	if rawData == "" {
		return ""
	}
	var d struct {
		Prefix string `json:"prefix"`
	}
	if err := json.Unmarshal([]byte(rawData), &d); err != nil {
		return ""
	}
	return strings.TrimSpace(d.Prefix)
}

// nodePrefixByID maps every configured compatible node id to its user-chosen
// prefix, so model ids can be exported as "atri/..." instead of the generated
// "openai-compatible-chat-<uuid>/...". Shared by /v1/models and /v1/models/info
// so the two cannot disagree about a model's alias.
func (h *ChatHandler) nodePrefixByID() map[string]string {
	out := map[string]string{}
	if h.Repo == nil {
		return out
	}
	nodes, err := h.Repo.GetAllProviderNodes()
	if err != nil {
		return out
	}
	for _, n := range nodes {
		if nd := parseNodePrefix(n.Data); nd != "" {
			out[n.ID] = nd
		}
	}
	return out
}

// aliveAliases is the set of provider keys a request could actually reach:
// known providers, known provider aliases (gh → github), configured nodes and
// their prefixes, and any provider that has a connection. A custom model whose
// alias is outside this set is an orphan — its node was deleted upstream while
// only its customModels survived — and must not be advertised. Upstream behaves
// identically: `buildConnectedProviderIds` is only called for providers present
// in `activeConnectionByProvider`.
//
// Including ProviderAliasMap is load-bearing: `gh`, `oc`, `cl` and `cbai` are
// aliases, not connections, and their models must keep being listed.
//
// tokenLimits resolves one model's token limits. Precedence: a curated
// override the operator pinned by hand, then the numbers the upstream
// published when the model was imported, then the static token-family tables.
func (h *ChatHandler) tokenLimits(provider, model string) (int, int) {
	ctxLen, maxOut := providers.GetModelTokenLimitsFor(provider, model)
	if h == nil || h.Repo == nil || providers.HasCatalogLimitOverride(provider, model) {
		return ctxLen, maxOut
	}
	bare := model
	if i := strings.LastIndex(bare, "/"); i >= 0 {
		bare = bare[i+1:]
	}
	for _, key := range []string{provider, providers.ResolveAlias(provider)} {
		if lim, ok := h.cachedModelLimits(key)[bare]; ok {
			if lim[0] > 0 {
				ctxLen = lim[0]
			}
			if lim[1] > 0 {
				maxOut = lim[1]
			}
			break
		}
	}
	return ctxLen, maxOut
}

// cachedModelLimits returns the context window / max output recorded in the
// model cache at import time, keyed by model id. Providers whose listing
// publishes no limits yield an empty map, and the static tables stay in charge.
func (h *ChatHandler) cachedModelLimits(keys ...string) map[string][2]int {
	if h.Repo == nil {
		return nil
	}
	rows, err := h.Repo.ListCachedModels(keys...)
	if err != nil {
		return nil
	}
	out := make(map[string][2]int, len(rows))
	for _, m := range rows {
		if m.ContextWindow > 0 || m.MaxOutput > 0 {
			out[m.ModelID] = [2]int{m.ContextWindow, m.MaxOutput}
		}
	}
	return out
}

// cachedModelIDs returns the model ids imported for a provider, looked up under
// both the canonical id and its alias because the dashboard keys the cache by
// whichever spelling the import used (Cloudflare's live list is stored as "cf"
// while the connection's provider id is "cloudflare-ai").
//
// Returns nil when the cache is empty, so callers keep their registry fallback.
func (h *ChatHandler) cachedModelIDs(provID, outputAlias string) []string {
	if h.Repo == nil {
		return nil
	}
	// Every spelling the cache might have been written under. An import keyed
	// by a different alias than the one this list renders is the bug that made
	// Perch invisible here: the rows were stored under "perchai" while
	// GetProviderAlias returned "pch" (it picks whichever alias the map
	// iteration reached first), so the lookup missed them entirely and
	// /v1/models advertised nothing for a provider that had just imported four
	// models.
	keys := []string{provID}
	add := func(k string) {
		if k == "" || k == provID {
			return
		}
		for _, existing := range keys {
			if existing == k {
				return
			}
		}
		keys = append(keys, k)
	}
	add(outputAlias)
	add(providers.ResolveAlias(provID))
	add(providers.ResolveAlias(outputAlias))
	for _, a := range providers.AliasesFor(provID) {
		add(a)
	}
	if canon := providers.ResolveAlias(provID); canon != "" {
		for _, a := range providers.AliasesFor(canon) {
			add(a)
		}
	}

	cached, err := h.Repo.ListCachedModels(keys...)
	if err != nil || len(cached) == 0 {
		return nil
	}
	ids := make([]string, 0, len(cached))
	seen := make(map[string]bool, len(cached))
	for _, m := range cached {
		if m.ModelID == "" || seen[m.ModelID] {
			continue
		}
		seen[m.ModelID] = true
		ids = append(ids, m.ModelID)
	}
	return ids
}

func (h *ChatHandler) aliveAliases() map[string]bool {
	alive := map[string]bool{}
	for k := range providers.KnownProviders {
		alive[k] = true
	}
	for k := range providers.ProviderAliasMap {
		alive[k] = true
	}
	if h.Repo == nil {
		return alive
	}
	if nodes, err := h.Repo.GetAllProviderNodes(); err == nil {
		for _, n := range nodes {
			alive[n.ID] = true
			if nd := parseNodePrefix(n.Data); nd != "" {
				alive[nd] = true
			}
		}
	}
	if conns, err := h.Repo.GetAllProviderConnections(); err == nil {
		for _, c := range conns {
			alive[c.Provider] = true
		}
	}
	return alive
}

// HandleModelsInfo returns metadata for a specific model.
// GET /v1/models/info?id={modelId}
func (h *ChatHandler) HandleModelsInfo(w http.ResponseWriter, r *http.Request) {
	modelID := r.URL.Query().Get("id")
	if modelID == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing id query parameter")
		return
	}

	modelInfo, err := h.resolveModel(modelID)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusNotFound, fmt.Sprintf("model not found: %s", modelID))
		return
	}

	ctxLen, maxOut := h.tokenLimits(modelInfo.Provider, modelID)

	// owned_by must be the short alias clients already receive from
	// /v1/models, never a generated node key. handleModels exports
	// "atri/Atria-Dawn-Preview" with owned_by "atri"; info must agree, so the
	// two endpoints cannot disagree about a model's owner id.
	owner := providers.NormalizeModelAlias(modelInfo.Provider, h.nodePrefixByID())

	info := map[string]any{
		"id":                    modelID,
		"object":                "model",
		"owned_by":              owner,
		"endpoint":              "/v1/chat/completions",
		"context_length":        ctxLen,
		"context_window":        ctxLen,
		"max_completion_tokens": maxOut,
		"max_input_tokens":      ctxLen - maxOut,
		"max_output_tokens":     maxOut,
	}
	if len(modelInfo.ComboModels) > 0 {
		info["combo"] = true
		info["strategy"] = modelInfo.Strategy
		info["models"] = modelInfo.ComboModels
	}

	handlerutil.WriteJSON(w, http.StatusOK, info)
}

// HandleModelsByKind returns models filtered by service kind.
// GET /v1/models/{kind}
func (h *ChatHandler) HandleModelsByKind(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if kind == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing kind")
		return
	}

	var data []map[string]any
	now := time.Now().Unix()

	endpoint := "/v1/chat/completions"

	for id, cfg := range providers.KnownProviders {
		var match bool
		switch kind {
		case "image":
			match = cfg.ImageURL != ""
		case "tts":
			match = cfg.TTSURL != ""
		case "stt":
			match = cfg.STTURL != ""
		case "embedding":
			match = strings.Contains(cfg.BaseURL, "/embeddings")
		case "web":
			match = false
		case "image-to-text":
			match = true
		}
		if !match {
			continue
		}
		if kind == "web" {
			endpoint = "/v1/search"
		}
		if kind == "image" {
			endpoint = "/v1/images/generations"
		}
		if kind == "tts" {
			endpoint = "/v1/audio/speech"
		}
		if kind == "stt" {
			endpoint = "/v1/audio/transcriptions"
		}
		if kind == "embedding" {
			endpoint = "/v1/embeddings"
		}
		if kind == "image-to-text" {
			endpoint = "/v1/chat/completions"
		}

		// For image generation the provider name alone is not a usable id: the
		// generation endpoint resolves "{alias}/{model}" and rejects a bare
		// alias ("could not resolve model: xai"). List the provider's actual
		// image models so discovery output can be fed straight back into
		// POST /v1/images/generations, with the params each one accepts.
		if kind == "image" {
			catalog := providers.ProviderModels[id]
			if len(catalog) == 0 {
				catalog = providers.ProviderModels[providers.ProviderAliasFor(id)]
			}
			emitted := false
			for _, modelID := range catalog {
				if !providers.IsImageModelID(modelID) {
					continue
				}
				data = append(data, map[string]any{
					"id":         id + "/" + modelID,
					"object":     "model",
					"kind":       kind,
					"owned_by":   id,
					"endpoint":   endpoint,
					"created":    now,
					"params":     []string{"n", "size", "quality", "response_format"},
					"capability": "image",
				})
				emitted = true
			}
			if emitted {
				continue
			}
			// Providers with an ImageURL but no catalog entries (recraft, xai
			// latest ids, user-defined nodes) still need an addressable id.
			data = append(data, map[string]any{
				"id":       id + "/" + providers.DefaultImageModel(id),
				"object":   "model",
				"kind":     kind,
				"owned_by": id,
				"endpoint": endpoint,
				"created":  now,
				"params":   []string{"n", "size", "quality", "response_format"},
			})
			continue
		}

		data = append(data, map[string]any{
			"id":       id,
			"object":   "model",
			"kind":     kind,
			"owned_by": id,
			"endpoint": endpoint,
			"created":  now,
		})
	}

	if data == nil {
		data = []map[string]any{}
	}

	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

// HandleModelLookup handles GET /v1/models/* catch-all for both kind filtering and provider/model lookup.
// Port of Next.js src/app/api/v1/models/[...model]/route.js (#3588).
// - GET /v1/models/{kind} -> list filtered by capability (image, tts, stt, embedding, image-to-text, web)
// - GET /v1/models/{provider}/{model} -> single model lookup (e.g. cc/claude-sonnet-5)
func (h *ChatHandler) HandleModelLookup(w http.ResponseWriter, r *http.Request) {
	// Extract suffix after /models
	path := r.URL.Path
	idx := strings.Index(path, "/models")
	if idx == -1 {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid path")
		return
	}
	suffix := strings.TrimPrefix(path[idx+len("/models"):], "/")
	// Handle wildcard "*" when no suffix (chi may pass "*")
	if suffix == "*" || suffix == "" {
		suffix = r.PathValue("*")
		if suffix == "" {
			suffix = r.PathValue("kind")
		}
	}
	// Fallback to chi wildcard or kind param
	if suffix == "" {
		if v := r.PathValue("*"); v != "" {
			suffix = v
		} else if v := r.PathValue("kind"); v != "" {
			suffix = v
		}
	}
	suffix = strings.Trim(suffix, "/")
	if decoded, err := url.PathUnescape(suffix); err == nil {
		suffix = decoded
	}
	// Normalize: handle encoded slash in single segment e.g. "cc%2Fclaude-sonnet-5"
	suffix = strings.TrimSpace(suffix)
	if suffix == "" {
		h.HandleModels(w, r)
		return
	}

	// Known kind slugs
	kindSlugMap := map[string]bool{
		"image":         true,
		"tts":           true,
		"stt":           true,
		"embedding":     true,
		"image-to-text": true,
		"web":           true,
	}
	// If suffix is a known kind without slash, delegate to kind handling
	if kindSlugMap[suffix] && !strings.Contains(suffix, "/") {
		// Reuse HandleModelsByKind logic by setting path value
		r.SetPathValue("kind", suffix)
		h.HandleModelsByKind(w, r)
		return
	}

	// Otherwise treat as provider/model ID lookup
	data := h.buildModelsList()
	for _, m := range data {
		if m.ID == suffix {
			handlerutil.WriteJSON(w, http.StatusOK, m)
			return
		}
	}
	// Also try without provider prefix? No, must be exact.

	handlerutil.WriteJSON(w, http.StatusNotFound, map[string]any{
		"error": map[string]any{
			"message": fmt.Sprintf("The model '%s' does not exist or you do not have access to it.", suffix),
			"type":    "invalid_request_error",
			"code":    "model_not_found",
		},
	})
}

// HandleAudioVoices lists available TTS voices for a provider.
// GET /v1/audio/voices?provider={alias}
func (h *ChatHandler) HandleAudioVoices(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if provider == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing provider query parameter")
		return
	}

	p := resolveProviderAlias(provider)
	cfg, ok := providers.KnownProviders[p]
	if !ok {
		handlerutil.WriteJSONError(w, http.StatusNotFound, fmt.Sprintf("unknown provider: %s", provider))
		return
	}

	voicesURL := cfg.VoicesURL
	if voicesURL == "" && cfg.TTSURL != "" {
		voicesURL = strings.TrimSuffix(cfg.TTSURL, "/text-to-speech") + "/voices"
	}
	if voicesURL == "" {
		handlerutil.WriteJSONError(w, http.StatusNotFound, fmt.Sprintf("no voices endpoint for provider: %s", provider))
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), "GET", voicesURL, nil)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("create request: %v", err))
		return
	}
	if cfg.AuthHeader != "" && cfg.DefaultAPIKey != "" {
		handlerutil.SetAuthHeader(req, cfg.DefaultAPIKey, cfg.AuthHeader, cfg.AuthScheme)
	}

	resp, err := h.Client.Do(req)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", err))
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// HandleCountTokens estimates Anthropic-format token count.
// POST /v1/messages/count_tokens
func (h *ChatHandler) HandleCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	inputTokens := estimateAnthropicTokens(body)
	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"input_tokens": inputTokens,
	})
}

// EstimateAnthropicTokens estimates input token count from Claude-format body.
func EstimateAnthropicTokens(body []byte) int {
	return estimateAnthropicTokens(body)
}

// estimateAnthropicTokens estimates input token count from Claude-format body.
// Matches JS estimateAnthropicInputTokens in count_tokens/route.js.
func estimateAnthropicTokens(body []byte) int {
	var msg struct {
		System any   `json:"system"`
		Tools  []any `json:"tools"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		return 0
	}

	var totalChars int
	if sysStr, ok := msg.System.(string); ok {
		totalChars += len(sysStr)
	} else if sysArr, ok := msg.System.([]any); ok {
		for _, item := range sysArr {
			totalChars += countValueChars(item)
		}
	}

	var req struct {
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err == nil {
		for _, m := range req.Messages {
			totalChars += messageContentChars(m.Content)
		}
	}

	var toolsReq struct {
		Tools []any `json:"tools"`
	}
	if err := json.Unmarshal(body, &toolsReq); err == nil {
		for _, t := range toolsReq.Tools {
			totalChars += countValueChars(t)
		}
	}

	if totalChars == 0 {
		totalChars = len(body)
	}
	return (totalChars + 3) / 4
}

// CountValueChars counts text characters in a generic JSON value.
func CountValueChars(v any) int {
	return countValueChars(v)
}

func countValueChars(v any) int {
	if v == nil {
		return 0
	}
	switch val := v.(type) {
	case string:
		return len(val)
	case []byte:
		return len(val)
	case float64:
		return len(fmt.Sprintf("%v", val))
	case bool:
		if val {
			return 4
		}
		return 5
	case []any:
		n := 0
		for _, item := range val {
			n += countValueChars(item)
		}
		return n
	case map[string]any:
		n := 0
		for k, item := range val {
			n += len(k) + countValueChars(item)
		}
		return n
	}
	return 0
}

func messageContentChars(content any) int {
	if content == nil {
		return 0
	}
	switch c := content.(type) {
	case string:
		return len(c)
	case []any:
		n := 0
		for _, block := range c {
			n += contentBlockChars(block)
		}
		return n
	}
	return countValueChars(content)
}

// MessageContentChars counts characters in a message content field.
func MessageContentChars(msg any) int {
	return messageContentChars(msg)
}

// ContentBlockChars counts characters in a single content block.
func ContentBlockChars(block any) int {
	return contentBlockChars(block)
}

func contentBlockChars(block any) int {
	if block == nil {
		return 0
	}
	m, ok := block.(map[string]any)
	if !ok {
		return countValueChars(block)
	}
	switch m["type"] {
	case "text":
		return countValueChars(m["text"])
	case "tool_use":
		return countValueChars(m["name"]) + countValueChars(m["input"])
	case "tool_result":
		return countValueChars(m["content"])
	case "thinking":
		return countValueChars(m["thinking"])
	default:
		return countValueChars(block)
	}
}

// HandleOllamaChat handles Ollama-compatible /v1/api/chat endpoint.
// POST /v1/api/chat
// comboTokenLimits resolves the token limits to publish for a combo.
//
// A combo has no limits of its own, and asking by name alone falls through to
// the name-pattern guess, which reports the 128000/4096 default for every combo
// whose name is not a model id. That understates what the combo can serve: a
// combo of 1M-window models advertised 128K.
//
// Seats are fallbacks, not a pipeline: a request needs one seat, not all of
// them. The published figure is therefore the largest window any seat offers,
// because that is what the combo can actually serve. Taking the smallest would
// let one 4B helper model drag a 1M combo down to 128K. Seats are
// "provider/model" and the provider half is a UI alias, so it goes through
// resolveProviderAlias before the catalogue lookup.
func (h *ChatHandler) comboTokenLimits(c *models.Combo) (contextWindow int, maxOutput int) {
	var seats []string
	if err := json.Unmarshal([]byte(c.Models), &seats); err != nil {
		return providers.GetModelTokenLimitsFor("", c.Name)
	}

	var ctxWindow, outWindow int
	best := false
	for _, seat := range seats {
		// A seat is usually "provider/model", but the UI also accepts a bare
		// model id ("gemini-3.8-flash"), which belongs to no provider here.
		// Anything after the first '/' stays part of the model: seat ids such
		// as "z-ai/glm-5.2-free/nvidia/nemotron-3-..." carry a sub-route and
		// truncating to one segment would attribute another model's limits.
		prefix, model := "", seat
		if p, m, found := strings.Cut(seat, "/"); found && m != "" {
			prefix, model = p, m
		}
		if model == "" {
			continue
		}
		// Catalogue only: a seat the catalogue does not carry must not pin the
		// combo to a name-pattern guess, or "glm-5.2-free/..." would report
		// glm's limits for a model it does not host. A bare seat carries no
		// provider, so any provider listing the model is authoritative.
		ctx, out := lookupSeatLimits(resolveProviderAlias(prefix), model)
		if ctx <= 0 && out <= 0 {
			continue
		}
		if !best {
			ctxWindow, outWindow, best = ctx, out, true
			continue
		}
		if ctx > ctxWindow {
			ctxWindow = ctx
		}
		if out > outWindow {
			outWindow = out
		}
	}
	if !best {
		// No seat in the catalogue: fall back to the old name-based guess.
		return providers.GetModelTokenLimitsFor("", c.Name)
	}
	return ctxWindow, outWindow
}

// lookupSeatLimits resolves one combo seat against the catalogue. Seats are
// written as "provider/model" but the model half may itself carry a route
// ("glm-5.2-free/nvidia/nemotron-3-..."), and a seat may omit the provider
// entirely. The full model string is tried first; a route in front of it names
// the real host, so the segment after the last slash wins when the full string
// does not match.
func lookupSeatLimits(provider, model string) (contextWindow int, maxOutput int) {
	if ctx, out := providers.GetCatalogLimits(provider, model); ctx > 0 || out > 0 {
		return ctx, out
	}
	if idx := strings.LastIndex(model, "/"); idx != -1 {
		tail := model[idx+1:]
		if ctx, out := providers.GetCatalogLimits(provider, tail); ctx > 0 || out > 0 {
			return ctx, out
		}
		// The sub-route names the real host, not the seat's provider, so the
		// declaring provider is irrelevant once the tail is the whole model.
		return providers.GetCatalogLimitsAnyProvider(tail)
	}
	if provider == "" {
		return providers.GetCatalogLimitsAnyProvider(model)
	}
	return 0, 0
}

func (h *ChatHandler) HandleOllamaChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	// Ollama request format is close to OpenAI — forward to chat completions.
	newReq, _ := http.NewRequestWithContext(r.Context(), "POST", "/v1/chat/completions", bytes.NewReader(body))
	newReq.Header = r.Header
	h.HandleChatCompletions(w, newReq)
}
