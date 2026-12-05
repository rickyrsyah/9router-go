package dashboard

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	json "encoding/json/v2"
)

type batchSummary struct {
	Total         int      `json:"total"`
	Tested        int      `json:"tested"`
	Passed        int      `json:"passed"`
	Failed        int      `json:"failed"`
	Skipped       int      `json:"skipped"`
	StoppedEarly  bool     `json:"stoppedEarly"`
	AbortedReason string   `json:"abortedReason"`
	Removed       []string `json:"removedModelIds"`
}

type batchPayload struct {
	Results []modelTestResult `json:"results"`
	Summary batchSummary      `json:"summary"`
}

func batchProbeProxy(t *testing.T, respond func(model string, w http.ResponseWriter)) *atomic.Int64 {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &req)
		calls.Add(1)
		respond(req.Model, w)
	}))
	t.Cleanup(srv.Close)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	t.Setenv("PORT", strconv.Itoa(port))
	return &calls
}

func postBatch(t *testing.T, handler http.Handler, body string) (*httptest.ResponseRecorder, batchPayload) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/dashboard/providers/test/test-models", strings.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	var payload batchPayload
	_ = json.Unmarshal(w.Body.Bytes(), &payload)
	return w, payload
}

func okProbe(w http.ResponseWriter, model string) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
}

func TestBatchReturns200AndStopsAtSuccessQuorum(t *testing.T) {
	_, _, r := setupTestDashboard(t)
	calls := batchProbeProxy(t, func(model string, w http.ResponseWriter) { okProbe(w, model) })

	w, payload := postBatch(t, r, `{"models":["x/a","x/b","x/c"],"successQuorum":1,"delayMs":0}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("probed %d models, want 1 after success quorum", calls.Load())
	}
	if payload.Summary.Tested != 1 || payload.Summary.Passed != 1 || payload.Summary.Skipped != 2 {
		t.Fatalf("summary = %+v, want tested=1 passed=1 skipped=2", payload.Summary)
	}
	if !payload.Summary.StoppedEarly {
		t.Fatal("summary did not report stoppedEarly")
	}
}

func TestBatchReturns429WhenAllFailuresAreTransient(t *testing.T) {
	_, _, r := setupTestDashboard(t)
	calls := batchProbeProxy(t, func(model string, w http.ResponseWriter) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":{"message":"upstream down"}}`))
	})

	w, payload := postBatch(t, r, `{"models":["x/a","x/b"],"delayMs":0}`)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429: %s", w.Code, w.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("probed %d models, want 2", calls.Load())
	}
	if payload.Summary.Failed != 2 || payload.Summary.Passed != 0 {
		t.Fatalf("summary = %+v, want 2 failures", payload.Summary)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("429 response has no Retry-After")
	}
}

func TestBatchReturns502WhenAllFailuresArePermanent(t *testing.T) {
	_, _, r := setupTestDashboard(t)
	batchProbeProxy(t, func(model string, w http.ResponseWriter) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"message":"model does not exist"}}`))
	})

	w, payload := postBatch(t, r, `{"models":["x/a","x/b"],"delayMs":0}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", w.Code, w.Body.String())
	}
	if payload.Summary.Failed != 2 {
		t.Fatalf("summary = %+v, want 2 failures", payload.Summary)
	}
}

func TestBatchAbortsOn429AndPropagatesRetryAfter(t *testing.T) {
	_, _, r := setupTestDashboard(t)
	calls := batchProbeProxy(t, func(model string, w http.ResponseWriter) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":{"message":"slow down"}}`))
	})

	w, payload := postBatch(t, r, `{"models":["x/a","x/b","x/c"],"delayMs":0}`)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", w.Code)
	}
	if calls.Load() != 1 {
		t.Fatalf("probed %d models, want to abort after first 429", calls.Load())
	}
	if payload.Summary.AbortedReason != "rate_limited" {
		t.Fatalf("abortedReason = %q, want rate_limited", payload.Summary.AbortedReason)
	}
	if got := w.Header().Get("Retry-After"); got != "7" {
		t.Fatalf("Retry-After = %q, want 7", got)
	}
}

func TestModelTestBatchIntervalHonoursRPM(t *testing.T) {
	zero := 0
	if got := modelTestBatchInterval(&zero, 60); got < time.Second {
		t.Fatalf("interval at 60 RPM = %v, want at least 1s", got)
	}
	delay := 2000
	if got := modelTestBatchInterval(&delay, 60); got != 2*time.Second {
		t.Fatalf("interval = %v, want configured 2s", got)
	}
}
