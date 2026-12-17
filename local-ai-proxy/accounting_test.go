package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testModel      = "test-model"
	testStreamBody = `{"model":"test-model","stream":true}`
	testJSONBody   = `{"model":"test-model","stream":false}`
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) entries(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	raw := b.buf.String()
	b.mu.Unlock()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		entries = append(entries, entry)
	}
	return entries
}

func lastRequestLog(t *testing.T, entries []map[string]any) map[string]any {
	t.Helper()
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i]["msg"] == "request" {
			return entries[i]
		}
	}
	t.Fatal("no request log entry found")
	return nil
}

func newTestLoggerForBuffer(buf *syncLogBuffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func serveWithLogging(t *testing.T, h http.Handler, r *http.Request) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var logs syncLogBuffer
	rec := httptest.NewRecorder()
	LoggingMiddleware(newTestLoggerForBuffer(&logs), h).ServeHTTP(rec, r)
	return rec, lastRequestLog(t, logs.entries(t))
}

func newAccountingHandler(t *testing.T, upstream *httptest.Server, route *RouteResult, kind string, metrics *Metrics) *Handler {
	t.Helper()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	route.Candidates = []*url.URL{u}
	h := NewHandler(&fixedRouteRouter{route: route})
	if kind != "" {
		h.BackendKinds = map[string]string{upstream.URL: kind}
	}
	h.Metrics = metrics
	h.logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	return h
}

func accountingMap(t *testing.T, entry map[string]any) map[string]any {
	t.Helper()
	raw, ok := entry["token_accounting"]
	if !ok {
		t.Fatal("request log has no token_accounting object")
	}
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("token_accounting = %T; want object", raw)
	}
	return m
}

func assertAccountNumber(t *testing.T, m map[string]any, key string, want float64) {
	t.Helper()
	got, ok := m[key]
	if !ok {
		t.Fatalf("token_accounting missing %q", key)
	}
	f, ok := got.(float64)
	if !ok || f != want {
		t.Fatalf("token_accounting[%q] = %v (%T); want %v", key, got, got, want)
	}
}

func assertAccountNil(t *testing.T, m map[string]any, key string) {
	t.Helper()
	got, ok := m[key]
	if !ok {
		t.Fatalf("token_accounting missing %q", key)
	}
	if got != nil {
		t.Fatalf("token_accounting[%q] = %v; want null", key, got)
	}
}

func metricLine(t *testing.T, m *Metrics, metric string, labels map[string]string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, metric+"{") {
			continue
		}
		ok := true
		for k, v := range labels {
			if !strings.Contains(line, fmt.Sprintf(`%s=%q`, k, v)) {
				ok = false
				break
			}
		}
		if ok {
			return line
		}
	}
	t.Fatalf("metric %s with labels %v not found in:\n%s", metric, labels, rec.Body.String())
	return ""
}

func assertMetricValue(t *testing.T, m *Metrics, metric string, labels map[string]string, want string) {
	t.Helper()
	line := metricLine(t, m, metric, labels)
	if !strings.HasSuffix(line, " "+want) {
		t.Fatalf("metric line = %q; want value %s", line, want)
	}
}

func TestNonStreamingUsageCapturedLoggedAndMetriced(t *testing.T) {
	// Two choices verify n>1 does not multiply backend-reported usage.
	responseBody := `{"id":"x","choices":[{"message":{"content":"hello"}},{"message":{"content":"bye"}}],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens_details":{"reasoning_tokens":5}}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			t.Errorf("Accept-Encoding = %q; want identity", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responseBody)
	}))
	defer upstream.Close()

	metrics := NewMetrics()
	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Body: []byte(testJSONBody)}, BackendKindVLLM, metrics)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(testJSONBody)))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("X-User-Id", "alice")

	rec, entry := serveWithLogging(t, h, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", rec.Code)
	}
	if rec.Body.String() != responseBody {
		t.Fatalf("response body changed:\n got %s\nwant %s", rec.Body.String(), responseBody)
	}
	if entry["request_id"] == "" || entry["request_id"] == nil {
		t.Fatal("request_id not logged")
	}
	if entry["endpoint"] != "/v1/chat/completions" {
		t.Errorf("endpoint = %v; want /v1/chat/completions", entry["endpoint"])
	}
	if entry["backend"] != upstream.URL || entry["backend_kind"] != BackendKindVLLM {
		t.Errorf("backend = %v kind = %v; want %s/%s", entry["backend"], entry["backend_kind"], upstream.URL, BackendKindVLLM)
	}
	if entry["outcome"] != OutcomeCompleted || entry["attempts"] != float64(1) {
		t.Errorf("outcome = %v attempts = %v; want completed/1", entry["outcome"], entry["attempts"])
	}
	acct := accountingMap(t, entry)
	if acct["source"] != UsageSourceBackend || acct["eligible"] != true {
		t.Fatalf("accounting = %v; want authoritative backend usage", acct)
	}
	assertAccountNil(t, acct, "missing_reason")
	assertAccountNumber(t, acct, "input_tokens", 100)
	assertAccountNumber(t, acct, "cached_input_tokens", 80)
	assertAccountNumber(t, acct, "output_tokens", 20)
	assertAccountNumber(t, acct, "reasoning_output_tokens", 5)
	assertAccountNumber(t, acct, "total_tokens", 120)

	labels := map[string]string{"model": testModel, "backend": upstream.URL, "backend_kind": BackendKindVLLM}
	assertMetricValue(t, metrics, "local_ai_proxy_input_tokens_total", labels, "100")
	assertMetricValue(t, metrics, "local_ai_proxy_cached_input_tokens_total", labels, "80")
	assertMetricValue(t, metrics, "local_ai_proxy_output_tokens_total", labels, "20")
	assertMetricValue(t, metrics, "local_ai_proxy_reasoning_output_tokens_total", labels, "5")
	assertMetricValue(t, metrics, "local_ai_proxy_usage_requests_total", map[string]string{
		"model": testModel, "backend": upstream.URL, "backend_kind": BackendKindVLLM, "result": "reported",
	}, "1")
}

func TestNonStreamingMissingUsageIsLoggedMissing(t *testing.T) {
	responseBody := `{"id":"x","choices":[{"message":{"content":"no usage here"}}]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responseBody)
	}))
	defer upstream.Close()

	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Body: []byte(testJSONBody)}, BackendKindLlamaCPP, NewMetrics())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(testJSONBody)))
	req.Header.Set("Content-Type", "application/json")
	rec, entry := serveWithLogging(t, h, req)
	if rec.Body.String() != responseBody {
		t.Fatalf("response changed: %q", rec.Body.String())
	}
	acct := accountingMap(t, entry)
	if acct["source"] != UsageSourceMissing || acct["missing_reason"] != UsageMissingNoUsage {
		t.Fatalf("accounting = %v; want missing/no_usage", acct)
	}
}

func TestNonJSONResponsePassesThroughAndRecordsParseError(t *testing.T) {
	responseBody := append([]byte{0x00, 0xff, 0xfe}, []byte(`{"usage":{"prompt_tokens":999,"completion_tokens":999}}`)...)
	responseBody = append(responseBody, 0x80, 0x00)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(responseBody)
	}))
	defer upstream.Close()

	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Body: []byte(testJSONBody)}, BackendKindVLLM, NewMetrics())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(testJSONBody)))
	req.Header.Set("Content-Type", "application/json")
	rec, entry := serveWithLogging(t, h, req)
	if !bytes.Equal(rec.Body.Bytes(), responseBody) {
		t.Fatalf("binary response changed: got %q want %q", rec.Body.Bytes(), responseBody)
	}
	acct := accountingMap(t, entry)
	if acct["source"] != UsageSourceMissing || acct["missing_reason"] != UsageMissingParseError {
		t.Fatalf("accounting = %v; want missing/parse_error", acct)
	}
}

func TestMissingResponseContentTypeRecordsParseError(t *testing.T) {
	responseBody := `{"usage":{"prompt_tokens":9,"completion_tokens":1}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, responseBody)
	}))
	defer upstream.Close()

	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Body: []byte(testJSONBody)}, BackendKindVLLM, NewMetrics())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(testJSONBody)))
	req.Header.Set("Content-Type", "application/json")
	rec, entry := serveWithLogging(t, h, req)
	if rec.Body.String() != responseBody {
		t.Fatalf("response changed: %q", rec.Body.String())
	}
	acct := accountingMap(t, entry)
	if acct["source"] != UsageSourceMissing || acct["missing_reason"] != UsageMissingParseError {
		t.Fatalf("accounting = %v; want missing/parse_error", acct)
	}
}

func TestStreamingUsageInjectedAndSuppressed(t *testing.T) {
	content := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	usage := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n"
	done := "data: [DONE]\n\n"
	var upstreamReq map[string]any
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(body, &upstreamReq)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, content+usage+done)
	}))
	defer upstream.Close()

	metrics := NewMetrics()
	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Stream: true, Body: []byte(testStreamBody)}, BackendKindVLLM, metrics)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(testStreamBody)))
	req.Header.Set("Content-Type", "application/json")

	rec, entry := serveWithLogging(t, h, req)
	if rec.Body.String() != content+done {
		t.Fatalf("client body = %q; want content + DONE (usage chunk suppressed)", rec.Body.String())
	}
	mu.Lock()
	opts, _ := upstreamReq["stream_options"].(map[string]any)
	mu.Unlock()
	if opts == nil || opts["include_usage"] != true {
		t.Fatalf("upstream stream_options = %v; want include_usage=true", opts)
	}
	acct := accountingMap(t, entry)
	assertAccountNumber(t, acct, "input_tokens", 10)
	assertAccountNumber(t, acct, "output_tokens", 2)
	assertAccountNumber(t, acct, "total_tokens", 12)
}

func TestStreamingUsageRequestedByClientIsForwarded(t *testing.T) {
	content := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	usage := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n"
	done := "data: [DONE]\n\n"
	all := content + usage + done
	reqBody := []byte(`{"model":"test-model","stream":true,"stream_options":{"include_usage":true}}`)
	var upstreamBody []byte
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		upstreamBody = b
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, all)
	}))
	defer upstream.Close()

	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Stream: true, Body: reqBody}, BackendKindVLLM, NewMetrics())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	rec, entry := serveWithLogging(t, h, req)

	if rec.Body.String() != all {
		t.Fatalf("client body changed: %q", rec.Body.String())
	}
	if !bytes.Equal(upstreamBody, reqBody) {
		t.Fatalf("upstream body changed:\n got %s\nwant %s", upstreamBody, reqBody)
	}
	acct := accountingMap(t, entry)
	assertAccountNumber(t, acct, "input_tokens", 10)
}

func TestStreamingUnknownBackendIsNotInstrumented(t *testing.T) {
	var upstreamBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	reqBody := []byte(testStreamBody)
	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Stream: true, Body: reqBody}, "", NewMetrics())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	_, entry := serveWithLogging(t, h, req)

	if bytes.Contains(upstreamBody, []byte("stream_options")) {
		t.Fatalf("unknown backend unexpectedly got stream_options: %s", upstreamBody)
	}
	acct := accountingMap(t, entry)
	if acct["source"] != UsageSourceMissing || acct["missing_reason"] != UsageMissingNoUsageChunk {
		t.Fatalf("accounting = %v; want missing/no_usage_chunk", acct)
	}
}

func TestStreamingInjectionFallsBackAndRemembersCapability(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var obj map[string]json.RawMessage
		_ = json.Unmarshal(body, &obj)
		if bytes.Contains(obj["stream_options"], []byte("true")) {
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"unknown stream_options"}`)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	source, err := NewYAMLSource([]Mapping{{Model: testModel, APIBase: upstream.URL}})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(NewModelRouter(source))
	h.BackendKinds = map[string]string{upstream.URL: BackendKindVLLM}
	h.Metrics = NewMetrics()
	h.logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(testStreamBody)))
		req.Header.Set("Content-Type", "application/json")
		rec, entry := serveWithLogging(t, h, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"ok"`) {
			t.Fatalf("request %d: status=%d body=%q", i+1, rec.Code, rec.Body.String())
		}
		if i == 0 {
			if entry["attempts"] != float64(2) {
				t.Errorf("first request attempts = %v; want 2", entry["attempts"])
			}
			acct := accountingMap(t, entry)
			if acct["source"] != UsageSourceMissing || acct["missing_reason"] != UsageMissingNoUsageChunk {
				t.Errorf("accounting = %v; want missing/no_usage_chunk", acct)
			}
		} else if entry["attempts"] != float64(1) {
			t.Errorf("second request attempts = %v; want 1 (capability cached)", entry["attempts"])
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("upstream saw %d attempts; want 3", len(bodies))
	}
	if !bytes.Contains(bodies[0], []byte("stream_options")) {
		t.Errorf("first attempt did not inject stream_options: %s", bodies[0])
	}
	for _, b := range bodies[1:] {
		if bytes.Contains(b, []byte("stream_options")) {
			t.Errorf("fallback/later attempt still injected stream_options: %s", b)
		}
	}
}

func TestInjectionFallbackDoesNotDisableWhenOriginalAlsoRejects(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"bad request"}`)
	}))
	defer upstream.Close()

	source, err := NewYAMLSource([]Mapping{{Model: testModel, APIBase: upstream.URL}})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(NewModelRouter(source))
	h.BackendKinds = map[string]string{upstream.URL: BackendKindVLLM}
	h.Metrics = NewMetrics()
	h.logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(testStreamBody)))
		req.Header.Set("Content-Type", "application/json")
		rec, _ := serveWithLogging(t, h, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("request %d: status = %d; want 400", i+1, rec.Code)
		}
	}
	if h.injectionDisabled(upstream.URL) {
		t.Fatal("injection was disabled after both injected and original bodies got 400")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("upstream saw %d attempts; want 4", len(bodies))
	}
	for _, i := range []int{0, 2} {
		if !bytes.Contains(bodies[i], []byte("stream_options")) {
			t.Errorf("request attempt %d did not inject stream_options: %s", i, bodies[i])
		}
	}
}

func TestRetryAcrossBackendsRecordsOnlyCommittedUsage(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"busy"}`)
	}))
	defer failing.Close()
	responseBody := `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
	serving := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responseBody)
	}))
	defer serving.Close()

	first := mustURL(t, failing.URL)
	second := mustURL(t, serving.URL)
	load := NewLoadCounter()
	load.Inc(second.String())
	metrics := NewMetrics()
	h := NewHandler(&fixedRouteRouter{route: &RouteResult{
		Model:      testModel,
		Body:       []byte(testJSONBody),
		Candidates: []*url.URL{first, second},
	}})
	h.BackendKinds = map[string]string{failing.URL: BackendKindVLLM, serving.URL: BackendKindVLLM}
	h.Load = load
	h.Metrics = metrics
	h.logger = slog.New(slog.NewJSONHandler(io.Discard, nil))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(testJSONBody)))
	req.Header.Set("Content-Type", "application/json")
	rec, entry := serveWithLogging(t, h, req)
	if rec.Code != http.StatusOK || rec.Body.String() != responseBody {
		t.Fatalf("status=%d body=%q; want committed response from second backend", rec.Code, rec.Body.String())
	}
	if entry["attempts"] != float64(2) || entry["backend"] != serving.URL || entry["outcome"] != OutcomeCompleted {
		t.Fatalf("log = %v; want attempts=2 backend=%s completed", entry, serving.URL)
	}
	acct := accountingMap(t, entry)
	assertAccountNumber(t, acct, "input_tokens", 7)
	assertAccountNumber(t, acct, "output_tokens", 3)

	labels := map[string]string{"model": testModel, "backend": serving.URL, "backend_kind": BackendKindVLLM}
	assertMetricValue(t, metrics, "local_ai_proxy_input_tokens_total", labels, "7")
	metricRec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if strings.Contains(metricRec.Body.String(), fmt.Sprintf(`local_ai_proxy_input_tokens_total{backend=%q`, failing.URL)) {
		t.Fatalf("failed attempt contributed token totals:\n%s", metricRec.Body.String())
	}
}

func TestMultipartOCRPassthroughUnchanged(t *testing.T) {
	var reqBody bytes.Buffer
	mw := multipart.NewWriter(&reqBody)
	if err := mw.SetBoundary("TESTBOUNDARY"); err != nil {
		t.Fatal(err)
	}
	filePart, err := mw.CreateFormFile("files", "scan.pdf")
	if err != nil {
		t.Fatal(err)
	}
	binaryPayload := append([]byte{0x00, 0xff, 0xfe}, []byte(`{"usage":{"prompt_tokens":999,"completion_tokens":999}}`)...)
	binaryPayload = append(binaryPayload, 0x80, '\r', '\n', 'x')
	if _, err := filePart.Write(binaryPayload); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("model", "document-parse"); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("backend", "vlm-engine"); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	multipartBody := append([]byte(nil), reqBody.Bytes()...)
	contentType := mw.FormDataContentType()
	zipPayload := append([]byte("PK\x03\x04"), []byte(`{"usage":{"prompt_tokens":123}}`+strings.Repeat("\x00", 32))...)

	var gotBody []byte
	var gotContentType string
	var gotPath string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = b
		gotContentType = r.Header.Get("Content-Type")
		gotPath = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(zipPayload)
	}))
	defer upstream.Close()

	source, err := NewYAMLSource([]Mapping{{Model: "document-parse", APIBase: upstream.URL}})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(NewModelRouter(source))
	h.Metrics = NewMetrics()
	h.logger = slog.New(slog.NewJSONHandler(io.Discard, nil))

	req := httptest.NewRequest(http.MethodPost, "/v1/file_parse", bytes.NewReader(multipartBody))
	req.Header.Set("Content-Type", contentType)
	rec, entry := serveWithLogging(t, h, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), zipPayload) {
		t.Fatalf("ZIP response changed: got %q want %q", rec.Body.Bytes(), zipPayload)
	}
	if rec.Header().Get("Content-Type") != "application/zip" {
		t.Errorf("response Content-Type = %q; want application/zip", rec.Header().Get("Content-Type"))
	}
	mu.Lock()
	if !bytes.Equal(gotBody, multipartBody) {
		t.Errorf("upstream multipart body changed (len got=%d want=%d)", len(gotBody), len(multipartBody))
	}
	if gotContentType != contentType {
		t.Errorf("upstream Content-Type = %q; want %q", gotContentType, contentType)
	}
	if gotPath != "/file_parse" {
		t.Errorf("upstream path = %q; want /file_parse", gotPath)
	}
	mu.Unlock()
	if entry["endpoint"] != "/v1/file_parse" {
		t.Errorf("logged endpoint = %v; want /v1/file_parse", entry["endpoint"])
	}
	if _, ok := entry["token_accounting"]; ok {
		t.Errorf("multipart OCR request unexpectedly got token_accounting: %v", entry["token_accounting"])
	}
}

func TestMultipartToGenerationEndpointIsNotInstrumented(t *testing.T) {
	var reqBody bytes.Buffer
	mw := multipart.NewWriter(&reqBody)
	if err := mw.SetBoundary("TESTBOUNDARY"); err != nil {
		t.Fatal(err)
	}
	part, _ := mw.CreateFormFile("file", "a.bin")
	_, _ = part.Write([]byte{0x00, 0xff, '{', '"', 's', 't', 'r', 'e', 'a', 'm', '"', ':', 't', 'r', 'u', 'e', '}'})
	_ = mw.WriteField("model", testModel)
	_ = mw.Close()
	body := append([]byte(nil), reqBody.Bytes()...)
	var gotBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":99,"completion_tokens":1}}`)
	}))
	defer upstream.Close()

	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Body: body}, BackendKindVLLM, NewMetrics())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	_, entry := serveWithLogging(t, h, req)

	if !bytes.Equal(gotBody, body) {
		t.Fatal("multipart request body was modified")
	}
	if _, ok := entry["token_accounting"]; ok {
		t.Errorf("multipart request to generation endpoint got token_accounting: %v", entry["token_accounting"])
	}
}

func TestFormAndMalformedContentTypesAreNotInstrumented(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        []byte
	}{
		{"urlencoded", "application/x-www-form-urlencoded", []byte("model=test-model&stream=true")},
		{"malformed multipart", "multipart/form-data; =broken", []byte("model=test-model&stream=true")},
		{"missing", "", []byte(`{"model":"test-model","stream":true}`)},
		{"plain text", "text/plain", []byte(`{"model":"test-model","stream":true}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody []byte
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":99,"completion_tokens":1}}`)
			}))
			defer upstream.Close()

			h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Stream: true, Body: tc.body}, BackendKindVLLM, NewMetrics())
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			_, entry := serveWithLogging(t, h, req)
			if !bytes.Equal(gotBody, tc.body) {
				t.Fatalf("upstream body changed: got %q want %q", gotBody, tc.body)
			}
			if _, ok := entry["token_accounting"]; ok {
				t.Fatalf("non-JSON request got token_accounting: %v", entry["token_accounting"])
			}
		})
	}
}

func TestResponsesStreamingUsageWithoutInjection(t *testing.T) {
	reqBody := []byte(`{"model":"test-model","stream":true,"input":"hello"}`)
	event := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":7,\"total_tokens\":12,\"input_tokens_details\":{\"cached_tokens\":2},\"output_tokens_details\":{\"reasoning_tokens\":3}}}}\n\n"
	var upstreamBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, event)
	}))
	defer upstream.Close()

	h := newAccountingHandler(t, upstream, &RouteResult{Model: testModel, Stream: true, Body: reqBody}, BackendKindVLLM, NewMetrics())
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	rec, entry := serveWithLogging(t, h, req)

	if rec.Body.String() != event {
		t.Fatalf("Responses event changed: %q", rec.Body.String())
	}
	if !bytes.Equal(upstreamBody, reqBody) {
		t.Fatalf("Responses upstream body changed: %s", upstreamBody)
	}
	acct := accountingMap(t, entry)
	assertAccountNumber(t, acct, "input_tokens", 5)
	assertAccountNumber(t, acct, "cached_input_tokens", 2)
	assertAccountNumber(t, acct, "output_tokens", 7)
	assertAccountNumber(t, acct, "reasoning_output_tokens", 3)
	assertAccountNumber(t, acct, "total_tokens", 12)
}

func TestStreamingClientDisconnectMarksUsageMissing(t *testing.T) {
	upstreamStarted := make(chan struct{})
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Send a usage chunk before blocking so the reader has a valid usage
		// object captured when the client disconnects; an aborted stream must
		// still be recorded as missing rather than authoritative.
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"+
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
		if rc := http.NewResponseController(w); rc != nil {
			_ = rc.Flush()
		}
		close(upstreamStarted)
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer upstream.Close()

	source, err := NewYAMLSource([]Mapping{{Model: testModel, APIBase: upstream.URL}})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(NewModelRouter(source))
	h.BackendKinds = map[string]string{upstream.URL: BackendKindVLLM}
	h.Metrics = NewMetrics()
	h.logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	var logs syncLogBuffer
	logger := newTestLoggerForBuffer(&logs)
	served := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		LoggingMiddleware(logger, h).ServeHTTP(w, r)
		close(served)
	}))
	defer proxy.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/v1/chat/completions", bytes.NewReader([]byte(testStreamBody)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	<-upstreamStarted
	got, err := readChunkWithTimeout(resp.Body, 2*time.Second)
	if err != nil {
		t.Fatalf("did not receive streamed event: %v", err)
	}
	if !bytes.Contains(got, []byte(`"content":"hi"`)) {
		t.Fatalf("client got %q; want streamed content", got)
	}
	resp.Body.Close()
	cancel()

	select {
	case <-served:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("proxy handler did not return after client disconnect")
	}
	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream was not canceled after client disconnect")
	}
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy handler did not return after client disconnect")
	}
	entry := lastRequestLog(t, logs.entries(t))
	if entry["outcome"] != OutcomeClientDisconnected {
		t.Errorf("outcome = %v; want client_disconnected", entry["outcome"])
	}
	acct := accountingMap(t, entry)
	if acct["source"] != UsageSourceMissing || acct["missing_reason"] != UsageMissingClientDisconnected {
		t.Fatalf("accounting = %v; want missing/client_disconnected", acct)
	}
}

func TestHealthCheckerRecordsAndPreservesBackendKind(t *testing.T) {
	var down bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m","owned_by":"vllm"}]}`)
	}))
	defer up.Close()

	u := mustURL(t, up.URL)
	hc := newTestHealthChecker(t, map[string][]*url.URL{"m": {u}})
	hc.checkAll(context.Background())
	if got := hc.Snapshot()[u.String()].Kind; got != BackendKindVLLM {
		t.Fatalf("kind = %q; want vllm", got)
	}
	down = true
	hc.checkAll(context.Background())
	if got := hc.Snapshot()[u.String()].Kind; got != BackendKindVLLM {
		t.Fatalf("kind after down = %q; want preserved vllm", got)
	}
}

func TestHealthzShowsConfiguredBackendKind(t *testing.T) {
	u := mustURL(t, "http://backend.example:8000")
	hc := &HealthChecker{states: map[string]BackendHealth{
		u.String(): {URL: u, State: StateHealthy, Kind: BackendKindUnknown},
	}}
	h := NewHandler(&fixedRouteRouter{route: &RouteResult{Model: testModel}})
	h.Health = hc
	h.BackendKinds = map[string]string{u.String(): BackendKindSGLang}

	rec := httptest.NewRecorder()
	h.serveHealthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", rec.Code)
	}
	var resp struct {
		Backends []healthzBackend `json:"backends"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Backends) != 1 || resp.Backends[0].Kind != BackendKindSGLang {
		t.Fatalf("backends = %+v; want kind %s", resp.Backends, BackendKindSGLang)
	}
}
