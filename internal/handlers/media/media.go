package media

import (
	"bytes"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"9router/proxy/internal/constants"
	"9router/proxy/internal/db"
	"9router/proxy/internal/handlers/chat"
	"9router/proxy/internal/handlers/shared"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/log"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy"
	"9router/proxy/internal/proxy/executor"
	"9router/proxy/internal/translator"
)

// MediaHandler handles embeddings, responses, audio, video, image, and web tool endpoints.
type MediaHandler struct {
	Repo       *db.Repo
	Client     *http.Client
	TokenSaver *shared.TokenSaverConfig
	ChatH      *chat.ChatHandler
}

// NewMediaHandler creates a MediaHandler instance.
func NewMediaHandler(repo *db.Repo, ts *shared.TokenSaverConfig, chatH *chat.ChatHandler) *MediaHandler {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 2 * time.Minute
	return &MediaHandler{
		Repo:       repo,
		Client:     &http.Client{Transport: transport, Timeout: 0},
		TokenSaver: ts,
		ChatH:      chatH,
	}
}

// mediaKindForEndpoint maps a media route to the ACL kind it exercises. The
// kinds match the registry's ServiceKinds vocabulary so one key restriction
// covers both chat and media surfaces consistently.
func mediaKindForEndpoint(endpoint string) string {
	switch {
	case strings.Contains(endpoint, "/embeddings"):
		return "embedding"
	case strings.Contains(endpoint, "/images"):
		return "image"
	case strings.Contains(endpoint, "/videos"):
		return "video"
	case strings.Contains(endpoint, "/audio/transcriptions"):
		return "stt"
	case strings.Contains(endpoint, "/audio/speech"):
		return "tts"
	case strings.Contains(endpoint, "/search"), strings.Contains(endpoint, "/scrape"), strings.Contains(endpoint, "/web/fetch"):
		return "web"
	default:
		// /responses and /responses/compact are chat-format endpoints.
		return "llm"
	}
}

// HandleEmbeddings forwards /v1/embeddings requests to upstream providers.
func (h *MediaHandler) HandleEmbeddings(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	var reqBody struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &reqBody); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if reqBody.Model == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing model")
		return
	}

	modelInfo, err := h.ChatH.ResolveModel(reqBody.Model)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if chat.EnforceModelACL(w, r, modelInfo, reqBody.Model, "embedding") {
		return
	}
	if h.rejectProviderLimit(w, modelInfo.Provider) {
		return
	}

	conn, connData, err := h.ChatH.GetBestConnection(modelInfo.Provider, modelInfo.ConnectionID, nil, modelInfo.Model)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusNotFound, err.Error())
		return
	}

	providerCfg, err := h.ChatH.GetProviderConfig(modelInfo.Provider, connData)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	apiKey := chat.ExtractAPIKey(connData)
	if apiKey == "" {
		handlerutil.WriteJSONError(w, http.StatusUnauthorized, "no API key found")
		return
	}

	embeddingsURL := buildEmbeddingsURL(providerCfg.BaseURL)
	finalBody := handlerutil.UpdateModelInBody(body, modelInfo.Model)

	req, err := http.NewRequestWithContext(r.Context(), "POST", embeddingsURL, strings.NewReader(string(finalBody)))
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("create request: %v", err))
		return
	}

	req.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
	handlerutil.SetAuthHeader(req, apiKey, providerCfg.AuthHeader, providerCfg.AuthScheme)

	start := time.Now()
	resp, err := h.Client.Do(req)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", err))
		return
	}
	defer resp.Body.Close()

	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)

	if resp.StatusCode == http.StatusOK {
		h.Repo.UpdateConnectionLastUsed(conn.ID, false)
		latencyMs := time.Since(start).Milliseconds()
		logInfo := &shared.UsageLogInfo{
			Provider:     modelInfo.Provider,
			Model:        modelInfo.Model,
			ConnectionID: conn.ID,
			APIKey:       apiKey,
			Endpoint:     "/embeddings",
		}
		h.ChatH.LogUsage(r.Context(), logInfo, nil, latencyMs, body, nil)
	}
}

// codexCompactPath is the compaction segment appended to a Responses base URL.
// Matches the reference implementation's `buildUrl` for the Codex executor.
const codexCompactPath = "/compact"

// responsesPath is the OpenAI Responses API path. openai's base URL points at the
// Chat Completions route, so the Responses path has to be supplied explicitly.
const responsesPath = "/responses"

// stripCompactMarker removes the "_compact" field that a client may send and
// that this proxy no longer needs once the target URL carries the intent.
//
// Reasons to remove it rather than forward it:
//   - It is not part of the OpenAI Responses schema, so an upstream that
//     validates the body answers 400 "unknown field".
//   - The reference implementation deletes it before dispatch.
//
// A body that does not carry the marker is returned unchanged, and a body that
// cannot be parsed is returned as-is so the upstream produces the real error
// rather than this helper masking it.
func stripCompactMarker(body []byte) []byte {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"_compact"`)) {
		return body
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	delete(m, "_compact")
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// HandleResponses handles OpenAI Responses API (/v1/responses).
func (h *MediaHandler) HandleResponses(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()

	h.forwardMediaRequest(w, r, body, "gpt-4o", "/responses")
}

// HandleResponsesCompact handles /v1/responses/compact.
//
// Compaction is not a different payload shape: it is the Responses request sent
// to the provider's compaction path, which returns a condensed transcript the
// client then continues from. Forwarding uses the "/responses/compact" endpoint
// so forwardMediaRequest appends the /compact segment to the provider base URL
// and the Codex executor is told to do the same. Converting the body to the Chat
// Completions shape here would lose the Responses-only fields the endpoint needs
// (input items, reasoning, tool outputs) and is what made this route fail.
func (h *MediaHandler) HandleResponsesCompact(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	h.forwardMediaRequest(w, r, body, "gpt-4o", "/responses/compact")
}

// HandleDecisions handles OpenAI Decisions API (/v1/decisions).
func (h *MediaHandler) HandleDecisions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()

	h.forwardMediaRequest(w, r, body, "drex-latest", "/decisions")
}

// HandleSystemOne handles Nace System One API (/v1/systemone).
func (h *MediaHandler) HandleSystemOne(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()

	h.forwardMediaRequest(w, r, body, "drex-latest", "/systemone")
}

// HandleImages handles /v1/images/generations.
func (h *MediaHandler) HandleImages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()
	h.forwardMediaRequest(w, r, body, "dall-e-3", "/v1/images/generations")
}

// HandleAudioSpeech handles /v1/audio/speech.
func (h *MediaHandler) HandleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()

	// Xiaomi MiMo TTS uses a chat-completions contract, not the OpenAI
	// /audio/speech shape (port of open-sse/handlers/ttsProviders/xiaomi-mimo.js).
	if h.isMiMoSpeech(body) {
		h.forwardMiMoSpeech(w, r, body)
		return
	}
	h.forwardMediaRequest(w, r, body, "tts-1", "/v1/audio/speech")
}

// isMiMoSpeech reports whether body.model resolves to the xiaomi-mimo provider.
func (h *MediaHandler) isMiMoSpeech(body []byte) bool {
	var reqBody struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &reqBody); err != nil || reqBody.Model == "" {
		return false
	}
	info, err := h.ChatH.ResolveModel(reqBody.Model)
	return err == nil && info != nil && info.Provider == "xiaomi-mimo"
}

// mimoTTSPrefix/voice defaults (open-sse/handlers/ttsProviders/xiaomi-mimo.js).
const (
	mimoDefaultModel = "mimo-v2.5-tts"
	mimoDefaultVoice = "mimo_default"
)

// parseMiMoModelVoice splits the model part as "modelId/voiceId" against the
// single known mimo model (port of _base.js parseModelVoice for this adapter).
func parseMiMoModelVoice(model string) (modelID, voiceID string) {
	switch {
	case model == "":
		return mimoDefaultModel, mimoDefaultVoice
	case model == mimoDefaultModel:
		return mimoDefaultModel, mimoDefaultVoice
	case strings.HasPrefix(model, mimoDefaultModel+"/"):
		return mimoDefaultModel, strings.TrimPrefix(model, mimoDefaultModel+"/")
	}
	if i := strings.LastIndex(model, "/"); i > 0 {
		return model[:i], model[i+1:]
	}
	return mimoDefaultModel, mimoDefaultVoice
}

// forwardMiMoSpeech synthesizes speech via Xiaomi MiMo's OpenAI-compatible
// chat-completions contract: target text in role:assistant, style/language
// instructions in role:user, voice via the top-level audio.voice field, audio
// returned base64 in choices[0].message.audio.data.
func (h *MediaHandler) forwardMiMoSpeech(w http.ResponseWriter, r *http.Request, body []byte) {
	var req struct {
		Model       string `json:"model"`
		Input       string `json:"input"`
		Style       string `json:"style"`
		Language    string `json:"language"`
		ResponseFmt string `json:"response_format"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(req.Input) == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "Missing required field: input")
		return
	}

	modelInfo, err := h.ChatH.ResolveModel(req.Model)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if h.rejectProviderLimit(w, modelInfo.Provider) {
		return
	}
	_, connData, err := h.ChatH.GetBestConnection(modelInfo.Provider, modelInfo.ConnectionID, nil, modelInfo.Model)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	providerCfg, err := h.ChatH.GetProviderConfig(modelInfo.Provider, connData)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	apiKey := chat.ExtractAPIKey(connData)
	if apiKey == "" {
		handlerutil.WriteJSONError(w, http.StatusUnauthorized, "no API key found")
		return
	}

	modelID, voiceID := parseMiMoModelVoice(modelInfo.Model)

	// Language and style are soft instructions; MiMo auto-detects the spoken
	// language of the text, the hint only nudges it (independent of the voice).
	var instructions []string
	if req.Language != "" {
		instructions = append(instructions, "Speak in "+req.Language+".")
	}
	if req.Style != "" {
		instructions = append(instructions, req.Style)
	}
	messages := []map[string]string{{"role": "assistant", "content": req.Input}}
	if len(instructions) > 0 {
		messages = append([]map[string]string{{"role": "user", "content": strings.Join(instructions, " ")}}, messages...)
	}

	payload, err := json.Marshal(map[string]any{
		"model":    modelID,
		"stream":   false,
		"messages": messages,
		"audio":    map[string]string{"format": "wav", "voice": voiceID},
	})
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	upstreamReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, providerCfg.BaseURL, bytes.NewReader(payload))
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("create request: %v", err))
		return
	}
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := h.Client.Do(upstreamReq)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", err))
		return
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	var data struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Choices []struct {
			Message struct {
				Audio struct {
					Data   string `json:"data"`
					Format string `json:"format"`
				} `json:"audio"`
			} `json:"message"`
		} `json:"choices"`
	}
	// Upstream body may be non-JSON; tolerate parse failure (JS wraps in try/catch).
	_ = json.Unmarshal(respBody, &data)

	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("MiMo TTS error (%d)", resp.StatusCode)
		switch {
		case data.Error != nil && data.Error.Message != "":
			msg = data.Error.Message
		case len(bytes.TrimSpace(respBody)) > 0:
			msg = string(bytes.TrimSpace(respBody))
		}
		handlerutil.WriteJSONError(w, http.StatusBadGateway, msg)
		return
	}

	audio, format := "", "wav"
	if len(data.Choices) > 0 {
		audio = data.Choices[0].Message.Audio.Data
		if data.Choices[0].Message.Audio.Format != "" {
			format = data.Choices[0].Message.Audio.Format
		}
	}
	if audio == "" {
		msg := "MiMo TTS returned no audio"
		if data.Error != nil && data.Error.Message != "" {
			msg = data.Error.Message
		}
		handlerutil.WriteJSONError(w, http.StatusBadGateway, msg)
		return
	}

	// response_format=json returns {audio, format}; default returns raw audio bytes.
	if req.ResponseFmt == "json" {
		handlerutil.WriteJSON(w, http.StatusOK, map[string]string{"audio": audio, "format": format})
		return
	}
	raw, err := base64.StdEncoding.DecodeString(audio)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, "MiMo TTS returned invalid audio")
		return
	}
	w.Header().Set("Content-Type", "audio/"+format)
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// HandleAudioTranscriptions handles /v1/audio/transcriptions.
func (h *MediaHandler) HandleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()
	h.forwardMediaRequest(w, r, body, "whisper-1", "/v1/audio/transcriptions")
}

// HandleVideoGenerations handles /v1/videos/generations.
func (h *MediaHandler) HandleVideoGenerations(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()
	h.forwardMediaRequest(w, r, body, "sora", "/v1/videos/generations")
}

// HandleVideoEdits handles /v1/videos/edits.
func (h *MediaHandler) HandleVideoEdits(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()
	h.forwardMediaRequest(w, r, body, "sora", "/v1/videos/edits")
}

// HandleVideoExtensions handles /v1/videos/extensions.
func (h *MediaHandler) HandleVideoExtensions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()
	h.forwardMediaRequest(w, r, body, "sora", "/v1/videos/extensions")
}

// HandleVideoGet handles GET /v1/videos/{id}.
func (h *MediaHandler) HandleVideoGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if strings.Contains(id, "..") || strings.Contains(id, "/") || strings.Contains(id, "\\") {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid video job id")
		return
	}
	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"id":     id,
		"status": "completed",
	})
}

// HandleSearch handles /v1/search.
func (h *MediaHandler) HandleSearch(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()
	h.forwardMediaRequest(w, r, body, "gpt-4o", "/v1/search")
}

// HandleScrape handles /v1/scrape.
func (h *MediaHandler) HandleScrape(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()
	h.forwardMediaRequest(w, r, body, "gpt-4o", "/v1/scrape")
}

// HandleWebFetch handles /v1/web/fetch.
func (h *MediaHandler) HandleWebFetch(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	defer r.Body.Close()
	h.forwardMediaRequest(w, r, body, "gpt-4o", "/v1/web/fetch")
}

// rejectProviderLimit writes a 429 and returns true when the provider budget is
// exhausted. Media requests are heavier than chat, so the check happens before
// any connection is selected or any upstream call is made.
func (h *MediaHandler) rejectProviderLimit(w http.ResponseWriter, provider string) bool {
	allowed, reason, retryAfter := h.ChatH.CheckProviderLimit(provider)
	if allowed {
		return false
	}
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	handlerutil.WriteJSONError(w, http.StatusTooManyRequests, reason)
	return true
}

func (h *MediaHandler) forwardMediaRequest(w http.ResponseWriter, r *http.Request, body []byte, defaultModel, endpoint string) {
	model := defaultModel
	var reqBody struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &reqBody); err == nil && reqBody.Model != "" {
		model = reqBody.Model
	}

	modelInfo, err := h.ChatH.ResolveModel(model)
	if err != nil {
		log.Warn("media", "resolve model failed", "endpoint", endpoint, "model", model, "error", err)
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Authorise before any upstream work. The kind follows the endpoint so the
	// eleven media routes need no per-route call.
	if chat.EnforceModelACL(w, r, modelInfo, model, mediaKindForEndpoint(endpoint)) {
		return
	}

	log.Debug("media", "forward request", "endpoint", endpoint, "model", model, "provider", modelInfo.Provider, "resolvedModel", modelInfo.Model)

	// Handle combo fallback if model is a combo
	if len(modelInfo.ComboModels) > 0 {
		var lastErr string
		for _, entry := range modelInfo.ComboModels {
			subInfo, err := h.ChatH.ResolveModel(entry)
			if err != nil {
				continue
			}
			if allowed, reason, _ := h.ChatH.CheckProviderLimit(subInfo.Provider); !allowed {
				lastErr = reason
				continue
			}
			if endpoint == "/v1/search" && subInfo.Provider == "antigravity" {
				if err := h.handleAntigravitySearch(w, r, body, subInfo); err == nil {
					return
				} else {
					lastErr = err.Error()
					continue
				}
			}
			if endpoint == "/v1/search" && (subInfo.Provider == "xquik" || subInfo.Provider == "xquik-search") {
				if err := h.handleXquikSearch(w, r, body, subInfo); err == nil {
					return
				} else {
					lastErr = err.Error()
					continue
				}
			}

			conn, connData, err := h.ChatH.GetBestConnection(subInfo.Provider, subInfo.ConnectionID, nil, subInfo.Model)
			if err != nil || conn == nil {
				lastErr = fmt.Sprintf("no connection for %s", subInfo.Provider)
				continue
			}
			providerCfg, err := h.ChatH.GetProviderConfig(subInfo.Provider, connData)
			if err != nil {
				lastErr = err.Error()
				continue
			}
			apiKey := chat.ExtractAPIKey(connData)
			if apiKey == "" {
				lastErr = "no API key"
				continue
			}

			finalBody := handlerutil.UpdateModelInBody(body, subInfo.Model)
			// Multiplexed endpoints resolve to the provider's dedicated sub-URL
			// (ImageURL/TTSURL/VideoURL) when it has one. Concatenating
			// BaseURL + endpoint lands on a path the provider does not serve.
			targetURL := chat.MultimodalPath(providerCfg, endpoint)
			method := r.Method
			// Use provider FetchURL for web/fetch when configured (e.g., ollama cloud)
			if endpoint == "/v1/web/fetch" && providerCfg.FetchURL != "" {
				targetURL = providerCfg.FetchURL
				if providerCfg.FetchMethod != "" {
					method = providerCfg.FetchMethod
				} else {
					method = "POST"
				}
				// Ollama cloud expects {"url": "https://..."} only
				if subInfo.Provider == "ollama" {
					var tmp struct {
						URL string `json:"url"`
					}
					if err := json.Unmarshal(body, &tmp); err == nil && tmp.URL != "" {
						if b, err := json.Marshal(map[string]string{"url": tmp.URL}); err == nil {
							finalBody = b
						}
					}
				}
			}
			req, err := http.NewRequestWithContext(r.Context(), method, targetURL, bytes.NewReader(finalBody))
			if err != nil {
				lastErr = err.Error()
				continue
			}
			for k, v := range r.Header {
				req.Header[k] = v
			}
			handlerutil.SetAuthHeader(req, apiKey, providerCfg.AuthHeader, providerCfg.AuthScheme)
			client := h.ChatH.GetClientForConnection(connData)
			resp, err := client.Do(req)
			if err != nil {
				log.Warn("media", "upstream combo request failed", "endpoint", endpoint, "provider", subInfo.Provider, "model", subInfo.Model, "conn", conn.ID[:min(8, len(conn.ID))], "error", err)
				lastErr = err.Error()
				continue
			}
			if resp.StatusCode >= 400 {
				errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1*1024))
				resp.Body.Close()
				log.Warn("media", "upstream combo error", "endpoint", endpoint, "provider", subInfo.Provider, "model", subInfo.Model, "conn", conn.ID[:min(8, len(conn.ID))], "status", resp.StatusCode, "body", string(errBody))
				lastErr = fmt.Sprintf("upstream status %d: %s", resp.StatusCode, string(errBody[:min(200, len(errBody))]))
				continue
			}
			defer resp.Body.Close()
			for k, v := range resp.Header {
				w.Header()[k] = v
			}
			w.WriteHeader(resp.StatusCode)
			io.Copy(w, resp.Body)
			h.Repo.UpdateConnectionLastUsed(conn.ID, false)
			return
		}
		handlerutil.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("all combo models failed: %s", lastErr))
		return
	}

	if h.rejectProviderLimit(w, modelInfo.Provider) {
		return
	}

	if endpoint == "/v1/search" && modelInfo.Provider == "antigravity" {
		if err := h.handleAntigravitySearch(w, r, body, modelInfo); err != nil {
			handlerutil.WriteJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}

	if endpoint == "/v1/search" && (modelInfo.Provider == "xquik" || modelInfo.Provider == "xquik-search") {
		if err := h.handleXquikSearch(w, r, body, modelInfo); err != nil {
			handlerutil.WriteJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}

	conn, connData, err := h.ChatH.GetBestConnection(modelInfo.Provider, modelInfo.ConnectionID, nil, modelInfo.Model)
	if err != nil || connData == nil {
		if cfg, ok := providers.KnownProviders[modelInfo.Provider]; ok && (cfg.NoAuth || cfg.DefaultAPIKey != "") {
			apiKey := cfg.DefaultAPIKey
			if apiKey == "" {
				apiKey = "public"
			}
			connData = &chat.ConnectionData{
				APIKey: apiKey,
			}
		} else {
			log.Warn("media", "no connection", "endpoint", endpoint, "provider", modelInfo.Provider, "model", modelInfo.Model, "error", err)
			handlerutil.WriteJSONError(w, http.StatusNotFound, fmt.Sprintf("no active connections for provider: %s", modelInfo.Provider))
			return
		}
	}

	providerCfg, err := h.ChatH.GetProviderConfig(modelInfo.Provider, connData)
	if err != nil {
		log.Error("media", "get provider config failed", "endpoint", endpoint, "provider", modelInfo.Provider, "error", err)
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	apiKey := chat.ExtractAPIKey(connData)
	if apiKey == "" {
		if providerCfg != nil && providerCfg.DefaultAPIKey != "" {
			apiKey = providerCfg.DefaultAPIKey
		} else {
			connIDStr := ""
			if conn != nil {
				connIDStr = conn.ID[:min(8, len(conn.ID))]
			}
			log.Warn("media", "no api key", "endpoint", endpoint, "provider", modelInfo.Provider, "conn", connIDStr)
			handlerutil.WriteJSONError(w, http.StatusUnauthorized, "no API key found")
			return
		}
	}

	finalBody := handlerutil.UpdateModelInBody(body, modelInfo.Model)
	client := h.ChatH.GetClientForConnection(connData)

	// Antigravity image models are not served by BaseURL + "/images/generations";
	// they go through the Gemini executor envelope (project + requestType +
	// inlineData parts). ForwardGemini already wraps the request and the
	// response normally happens inside the chat path, which the media route
	// never reaches. Detect the image model here and let the proxy handle it.
	if endpoint == "/v1/images/generations" && translator.IsAntigravityImageModel(modelInfo.Model) &&
		(modelInfo.Provider == "antigravity" || modelInfo.Provider == "antigravity-go") {
		if bodyPrompt(finalBody) == "" {
			handlerutil.WriteJSONError(w, http.StatusBadRequest, "Missing required field: prompt")
			return
		}
		if pid := antigravityProjectID(conn, connData); pid != "" {
			// A stored OAuth token is often just past expiry. The chat path
			// refreshes and retries on 401/403; the image path has to do the same
			// or it answers with Google's UNAUTHENTICATED text instead of an
			// image. ForwardGemini surfaces non-200 as *proxy.UpstreamError, so
			// read the status off the error rather than the response.
			// The caller's size (1024x1500 etc.) reaches Antigravity as an
			// aspect-ratio suffix on the model name; ForwardGemini reads it back
			// out via translator.ParseImageConfig. Without this the size is
			// dropped and everything renders 1:1.
			imageModel := modelWithSizeSuffix(modelInfo.Model, sizeFromImageBody(body))

			callUpstream := func(key string) (*http.Response, error) {
				resp, err := proxy.ForwardGemini(r.Context(), client, providerCfg, key, string(finalBody), false, pid, imageModel)
				if err != nil {
					var upErr *proxy.UpstreamError
					if errors.As(err, &upErr) && (upErr.StatusCode == http.StatusUnauthorized || upErr.StatusCode == http.StatusForbidden) {
						return nil, upErr
					}
					return nil, err
				}
				return resp, nil
			}

			resp, err := callUpstream(apiKey)
			if err != nil {
				var upErr *proxy.UpstreamError
				if errors.As(err, &upErr) {
					if connID := connectionIDOf(conn); connID != "" {
						if freshKey, _, rErr := h.ChatH.ForceRefreshOAuthToken(connID); rErr == nil && freshKey != "" {
							log.Info("media", "retry antigravity image after token refresh", "conn", connID)
							resp, err = callUpstream(freshKey)
						}
					}
				}
			}
			if err != nil {
				log.Error("media", "antigravity image forward failed", "provider", modelInfo.Provider, "model", modelInfo.Model, "error", err)
				handlerutil.WriteJSONError(w, http.StatusBadGateway, err.Error())
				return
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				log.Error("media", "antigravity image upstream error", "status", resp.StatusCode, "body", string(raw[:min(len(raw), 300)]))
				if ct := resp.Header.Get(constants.HeaderContentType); ct != "" {
					w.Header().Set(constants.HeaderContentType, ct)
				}
				w.WriteHeader(resp.StatusCode)
				w.Write(raw)
				return
			}
			if conn != nil {
				h.Repo.UpdateConnectionLastUsed(conn.ID, false)
			}
			writeImageResponse(w, r, raw, finalBody, modelInfo, resp.Header.Get(constants.HeaderContentType))
			return
		}
		log.Warn("media", "antigravity image without projectId, falling through", "model", modelInfo.Model)
	}

	// A compaction request is the same Responses payload sent to a different
	// upstream path. The reference implementation strips the client-only marker
	// and appends "/compact" to the URL; leaving it in the body makes the
	// provider reject the request for an unknown field.
	isCompact := endpoint == "/responses/compact"
	if isCompact {
		finalBody = stripCompactMarker(finalBody)
	}

	if (endpoint == "/responses" || endpoint == "/v1/responses" || isCompact) && (modelInfo.Provider == "opencode" || modelInfo.Provider == "opencode-go" || modelInfo.Provider == "antigravity" || modelInfo.Provider == "antigravity-go" || modelInfo.Provider == "codex") {
		exec := executor.Get(modelInfo.Provider)
		if (modelInfo.Provider == "antigravity" || modelInfo.Provider == "antigravity-go") && strings.Contains(modelInfo.Model, "muse-spark") {
			exec = executor.Get("opencode")
		}
		if exec != nil {
			var isStream bool
			var checkStream struct {
				Stream bool `json:"stream"`
			}
			if err := json.Unmarshal(body, &checkStream); err == nil {
				isStream = checkStream.Stream
			}

			connID := ""
			if conn != nil {
				connID = conn.ID
			}

			fwdErr := exec(w, &executor.Request{
				Ctx:           r.Context(),
				Client:        client,
				Config:        providerCfg,
				APIKey:        apiKey,
				Body:          finalBody,
				ModelName:     modelInfo.Model,
				IsStream:      isStream,
				IsCompact:     isCompact,
				TranslateResp: false,
				ConnectionID:  connID,
				SessionID:     handlerutil.ExtractSessionID(r),
				StartTime:     time.Now(),
			})
			if fwdErr != nil {
				log.Error("media", "executor request failed", "endpoint", endpoint, "provider", modelInfo.Provider, "model", modelInfo.Model, "error", fwdErr)
				handlerutil.WriteJSONError(w, http.StatusBadGateway, fwdErr.Error())
				return
			}
			if conn != nil {
				h.Repo.UpdateConnectionLastUsed(conn.ID, false)
			}
			return
		}
	}

	baseURL := strings.TrimRight(providerCfg.BaseURL, "/")
	if endpoint == responsesPath || endpoint == "/v1/responses" || isCompact {
		if strings.HasSuffix(baseURL, "/chat/completions") {
			baseURL = strings.TrimSuffix(baseURL, "/chat/completions")
		}
	}
	// The compact endpoint lives one segment below the Responses endpoint. The
	// base URL may or may not already carry the Responses path (openai's base is
	// .../v1/chat/completions, codex's is .../codex/responses), so the segment is
	// appended to whichever form the provider uses rather than assuming one.
	if isCompact {
		if strings.HasSuffix(baseURL, "/responses") {
			endpoint = codexCompactPath
		} else {
			endpoint = responsesPath + codexCompactPath
		}
	}
	// Same rule as the combo path above: a provider with a dedicated media
	// sub-URL is addressed through it, not through BaseURL + endpoint.
	targetURL := chat.MultimodalPath(providerCfg, endpoint)
	method := r.Method
	if endpoint == "/v1/web/fetch" && providerCfg.FetchURL != "" {
		targetURL = providerCfg.FetchURL
		if providerCfg.FetchMethod != "" {
			method = providerCfg.FetchMethod
		} else {
			method = "POST"
		}
		if modelInfo.Provider == "ollama" {
			var tmp struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal(body, &tmp); err == nil && tmp.URL != "" {
				if b, err := json.Marshal(map[string]string{"url": tmp.URL}); err == nil {
					finalBody = b
				}
			}
		}
	}
	req, err := http.NewRequestWithContext(r.Context(), method, targetURL, bytes.NewReader(finalBody))
	if err != nil {
		log.Error("media", "create request failed", "endpoint", endpoint, "error", err)
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to create request")
		return
	}

	for k, v := range r.Header {
		req.Header[k] = v
	}

	handlerutil.SetAuthHeader(req, apiKey, providerCfg.AuthHeader, providerCfg.AuthScheme)
	connIDStr := ""
	if conn != nil {
		connIDStr = conn.ID[:min(8, len(conn.ID))]
	}
	// Log search query for observability (was "nebak" before)
	if endpoint == "/v1/search" {
		var qb struct {
			Query  string `json:"query"`
			Prompt string `json:"prompt"`
		}
		_ = json.Unmarshal(body, &qb)
		q := qb.Query
		if q == "" {
			q = qb.Prompt
		}
		if q != "" {
			log.Info("request", "POST "+endpoint, "provider", modelInfo.Provider, "model", modelInfo.Model, "query", q, "conn", connIDStr)
		}
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		log.Error("media", "upstream request failed", "endpoint", endpoint, "provider", modelInfo.Provider, "model", modelInfo.Model, "conn", connIDStr, "error", err)
		handlerutil.WriteJSONError(w, http.StatusBadGateway, "upstream request failed")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1*1024))
		log.Warn("media", "upstream error", "endpoint", endpoint, "provider", modelInfo.Provider, "model", modelInfo.Model, "conn", connIDStr, "status", resp.StatusCode, "body", string(errBody))
		// Need to re-create body for copying
		resp.Body = io.NopCloser(bytes.NewReader(errBody))
	}

	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)

	if resp.StatusCode == http.StatusOK && conn != nil {
		h.Repo.UpdateConnectionLastUsed(conn.ID, false)
		latencyMs := time.Since(start).Milliseconds()
		logInfo := &shared.UsageLogInfo{
			Provider:     modelInfo.Provider,
			Model:        modelInfo.Model,
			ConnectionID: conn.ID,
			APIKey:       apiKey,
			Endpoint:     endpoint,
		}
		h.ChatH.LogUsage(r.Context(), logInfo, nil, latencyMs, body, nil)
	}
}

// BuildEmbeddingsURL converts a chat completions URL to an embeddings URL.
func BuildEmbeddingsURL(baseURL string) string {
	return buildEmbeddingsURL(baseURL)
}

func buildEmbeddingsURL(baseURL string) string {
	if strings.Contains(baseURL, "/chat/completions") {
		return strings.Replace(baseURL, "/chat/completions", "/embeddings", 1)
	}
	return strings.TrimRight(baseURL, "/") + "/embeddings"
}
