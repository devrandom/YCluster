package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ttftReader wraps an upstream response body to record the timestamp
// of the first non-empty Read. For streaming requests (SSE) that's
// "time to first token"; for non-streaming it's time to full-body
// delivery by the backend (which buffers until the generation is
// complete).
type ttftReader struct {
	inner io.Reader
	start time.Time
	once  sync.Once
	first time.Time
	seen  bool
}

func newTTFTReader(inner io.Reader, start time.Time) *ttftReader {
	return &ttftReader{inner: inner, start: start}
}

func (r *ttftReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 {
		r.once.Do(func() {
			r.first = time.Now()
			r.seen = true
		})
	}
	return n, err
}

func (r *ttftReader) TTFT() (time.Duration, bool) {
	if !r.seen {
		return 0, false
	}
	return r.first.Sub(r.start), true
}

// hopByHop headers must not be forwarded by a proxy (RFC 7230 §6.1).
// Content-Length is also skipped: Go's http client sets it from
// req.ContentLength, and copying the client's header causes duplicate
// or conflicting values when we've substituted the body.
var hopByHop = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
	"Content-Length":      {},
}

// Handler forwards requests to the backend chosen by Router. The inbound
// request's context is threaded into the upstream call so that a client
// disconnect cancels the upstream request.
type Handler struct {
	router Router
	client *http.Client
	logger *slog.Logger

	// Health is optional. When set, GET /healthz returns a JSON summary
	// of per-backend state.
	Health *HealthChecker

	// AuthHealthURL is the auth service's /healthz endpoint. GET /healthz
	// probes it and reports auth status, returning 503 when the auth
	// service is down. main applies DefaultAuthHealthURL when unset.
	AuthHealthURL string

	// authProbe caches AuthHealthURL's /healthz result on a short TTL so the
	// proxy's own /healthz doesn't open a fresh loopback connection to the
	// auth sidecar on every probe. Populated lazily; see authStatus.
	authCache *authProbe
	authOnce  sync.Once

	// Load, if set, is incremented around each upstream call so the
	// router can pick the least-loaded backend.
	Load LoadTracker

	// Affinity pins conversation-keyed requests to one backend so its
	// prefix cache stays warm across turns. The zero value disables it;
	// configureHandler installs the configured policy.
	Affinity AffinityPolicy

	// Metrics, if set, receives Prometheus observations from the
	// request path. Nil-safe.
	Metrics *Metrics

	// ACL, if set, gates per-request model access on X-User-Id and
	// X-User-Groups (which TrustedHeadersMiddleware has already
	// validated as coming from a trusted proxy). Nil disables checks.
	// Used as a fallback when ACLProvider is nil.
	ACL *ACLConfig

	// ACLProvider, if set, replaces ACL with a function called per
	// request — used to layer hot-reloading etcd rules on top of the
	// static YAML config. Returning nil disables checks for that
	// request. When ACLProvider is non-nil, the static ACL field is
	// ignored.
	ACLProvider func() *ACLConfig

	// Concurrency caps in-flight requests per (X-User-Id, model) and
	// queues the excess. Nil disables both.
	Concurrency *UserModelLimiter

	// BackendKinds overrides the kind inferred from /v1/models owned_by,
	// keyed by backend URL.
	BackendKinds map[string]string

	injectMu          sync.Mutex
	injectUnsupported map[string]time.Time
}

const injectionUnsupportedTTL = 10 * time.Minute

func (h *Handler) currentACL() *ACLConfig {
	if h.ACLProvider != nil {
		return h.ACLProvider()
	}
	return h.ACL
}

func (h *Handler) backendKind(u *url.URL) string {
	if u == nil {
		return BackendKindUnknown
	}
	if raw, ok := h.BackendKinds[u.String()]; ok {
		if kind := normalizeBackendKind(raw); kind != BackendKindUnknown {
			return kind
		}
	}
	if h.Health != nil {
		if bh, ok := h.Health.Snapshot()[u.String()]; ok && bh.Kind != "" {
			return normalizeBackendKind(bh.Kind)
		}
	}
	return BackendKindUnknown
}

func (h *Handler) injectionDisabled(backend string) bool {
	h.injectMu.Lock()
	defer h.injectMu.Unlock()
	until, ok := h.injectUnsupported[backend]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(h.injectUnsupported, backend)
		return false
	}
	return true
}

func (h *Handler) markInjectionUnsupported(backend string) {
	h.injectMu.Lock()
	defer h.injectMu.Unlock()
	if h.injectUnsupported == nil {
		h.injectUnsupported = make(map[string]time.Time)
	}
	h.injectUnsupported[backend] = time.Now().Add(injectionUnsupportedTTL)
}

func NewHandler(router Router) *Handler {
	// Disable HTTP keep-alives to upstream. LLM requests are long
	// (100ms–minutes) so the ~1ms saved by connection reuse is
	// negligible, while the default pool causes occasional POST
	// failures with "EOF" when a backend silently closes an idle
	// connection (Go's Transport can't retry non-idempotent POSTs).
	// Observed against mlx-server and llama.cpp setups.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	return &Handler{
		router: router,
		client: &http.Client{
			Transport: transport,
			// No Timeout — cancellation is driven by request context.
		},
		logger: slog.Default(),
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	modelRouted := h.router.Models() != nil
	endpoint := r.URL.Path
	SetRequestEndpoint(r.Context(), endpoint)

	// Operator endpoint: current backend health states + per-model rollup.
	if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
		h.serveHealthz(w, r)
		return
	}

	// For multi-backend routers, we own the /v1/models response.
	// Passthrough (Models()==nil) falls through to proxy the upstream.
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" && modelRouted {
		h.serveModelsList(w, r)
		return
	}

	// In model-routed mode, reject obvious non-API paths with 404
	// rather than handing them off to the body parser. Any path under
	// /v1/ is treated as a potential OpenAI-compatible endpoint — the
	// backend decides whether that specific endpoint actually exists,
	// so we avoid enumerating a list that would bit-rot as OpenAI and
	// backends add endpoints.
	if modelRouted && !strings.HasPrefix(r.URL.Path, "/v1/") {
		writeOpenAIError(w, http.StatusNotFound, "not_found_error",
			"unknown endpoint: "+r.URL.Path)
		SetRequestOutcome(r.Context(), OutcomeRejected)
		return
	}

	rewriteAPIPath(r)

	route, err := h.router.Route(r)
	if route != nil {
		SetRequestModel(r.Context(), route.Model)
		SetRequestStream(r.Context(), route.Stream)
	}
	if h.handleRouteError(w, r, err) {
		SetRequestOutcome(r.Context(), OutcomeRejected)
		return
	}

	if release, ok := h.admitRequest(w, r, route.Model); ok {
		defer release()
		h.dispatch(w, r, route, buildUsagePlan(r, route, endpoint))
	} else if r.Context().Err() != nil {
		SetRequestOutcome(r.Context(), OutcomeClientDisconnected)
	} else {
		SetRequestOutcome(r.Context(), OutcomeRejected)
	}
}

// classifyRouteError maps a Route() error to a stable metric label.
func classifyRouteError(err error) string {
	var superseded *SupersededError
	if errors.As(err, &superseded) {
		return RouteErrSuperseded
	}
	if errors.Is(err, ErrNoHealthyBackend) {
		return RouteErrNoHealthy
	}
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "unknown model"):
		return RouteErrUnknownModel
	case strings.Contains(msg, "too large"):
		return RouteErrBodyTooLarge
	default:
		return RouteErrInvalidRequest
	}
}

// dispatch tries each eligible backend in load-aware order. On the
// last remaining candidate (or when the body isn't replayable — i.e.
// passthrough single-backend mode), whatever response comes back is
// committed to the client verbatim. Earlier attempts are retried on
// transport errors and on retryableStatus (5xx/429/404 — see there);
// other 4xx are client errors that would fail identically everywhere,
// so they commit immediately instead of replaying non-idempotent
// inference work against every peer.
//
// Every retryable failure fires a Probe at that backend so the health
// checker re-verifies out-of-band. A 4xx is a "the backend answered";
// the probe decides if that backend stays routable.
func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request, route *RouteResult, plan *usagePlan) {
	remaining := route.Candidates
	for len(remaining) > 0 {
		if r.Context().Err() != nil {
			if plan != nil && plan.eligible && requestAttempts(r.Context()) > 0 {
				backend, kind := requestLastBackend(r.Context())
				h.finishUsage(r, plan, route.Model, backend, kind, OutcomeClientDisconnected,
					newMissingAccounting(UsageMissingClientDisconnected))
			} else {
				SetRequestOutcome(r.Context(), OutcomeClientDisconnected)
			}
			return
		}
		backend, affinity := PickBackendAffinity(remaining, h.loadRead(), route.AffinityKey, h.Affinity)
		if backend == nil {
			writeOpenAIError(w, http.StatusServiceUnavailable, "api_error", "no backend available")
			return
		}
		remaining = removeURL(remaining, backend)
		if affinity != "" && h.Metrics != nil {
			h.Metrics.ObserveAffinity(affinity)
		}
		lastTry := len(remaining) == 0 || route.Body == nil

		if done := h.tryOnce(w, r, route, plan, backend, route.Body, lastTry); done {
			return
		}
	}
}

// tryOnce issues one upstream request. Returns done=true if the
// response was committed to the client or if we emitted a terminal
// error; done=false signals "try the next candidate". When lastTry
// is true the response (success or failure) is committed verbatim.
func (h *Handler) tryOnce(w http.ResponseWriter, r *http.Request, route *RouteResult, plan *usagePlan, backend *url.URL, bodyBytes []byte, lastTry bool) bool {
	model := route.Model
	stream := route.Stream
	backendStr := backend.String()
	kind := h.backendKind(backend)
	start := time.Now()
	if h.Load != nil {
		h.Load.Inc(backendStr)
		h.Metrics.SetInflight(backendStr, h.Load.Count(backendStr))
		defer func() {
			h.Load.Dec(backendStr)
			h.Metrics.SetInflight(backendStr, h.Load.Count(backendStr))
		}()
	}

	// send performs one upstream HTTP request. Use *bytes.Reader (not
	// NopCloser) so Go's http client detects the type and sets
	// req.ContentLength; without this, the body goes out chunked, which
	// some backends reject with EOF.
	send := func(sendBody []byte) (*http.Response, context.CancelFunc, bool, error) {
		noteRequestAttempt(r.Context(), backendStr, kind)
		upstreamCtx, cancel := context.WithCancel(r.Context())
		var upstreamBody io.Reader
		if sendBody != nil {
			upstreamBody = bytes.NewReader(sendBody)
		} else {
			upstreamBody = r.Body
		}
		target := *backend
		target.Path = joinPath(target.Path, r.URL.Path)
		target.RawQuery = r.URL.RawQuery
		upstream, buildErr := http.NewRequestWithContext(upstreamCtx, r.Method, target.String(), upstreamBody)
		if buildErr != nil {
			cancel()
			return nil, nil, true, buildErr
		}
		copyHeaders(upstream.Header, r.Header)
		if plan != nil && plan.eligible {
			// The usage parser needs uncompressed JSON/SSE. Identity is
			// always acceptable content negotiation for these requests.
			upstream.Header.Set("Accept-Encoding", "identity")
		}
		resp, err := h.client.Do(upstream)
		if err != nil {
			cancel()
			return nil, nil, false, err
		}
		return resp, cancel, false, nil
	}

	useInjected := false
	if bodyBytes != nil && plan != nil && plan.eligible && plan.stream &&
		(kind == BackendKindVLLM || kind == BackendKindSGLang) && !h.injectionDisabled(backendStr) &&
		plan.prepareInjection(bodyBytes) && plan.injected && plan.injectBody != nil {
		useInjected = true
	}
	sentBody := bodyBytes
	if useInjected {
		sentBody = plan.injectBody
	}

	var resp *http.Response
	var cancel context.CancelFunc
	rejectedInjectionStatus := 0
	for {
		var buildErr bool
		var err error
		resp, cancel, buildErr, err = send(sentBody)
		if buildErr {
			h.logger.Warn("build upstream request failed", "err", err.Error())
			writeOpenAIError(w, http.StatusInternalServerError, "api_error", "failed to build upstream request")
			h.finishUsage(r, plan, model, backendStr, kind, OutcomeUpstreamError,
				newMissingAccounting(UsageMissingUpstreamError))
			return true
		}
		if err != nil {
			if r.Context().Err() != nil {
				h.finishUsage(r, plan, model, backendStr, kind, OutcomeClientDisconnected,
					newMissingAccounting(UsageMissingClientDisconnected))
				return true // client went away
			}
			h.probe(backend)
			h.Metrics.ObserveAttempt(model, backendStr, 0, false, 0)
			if lastTry {
				h.logger.Warn("upstream transport error", "err", err.Error(), "backend", backendStr)
				writeOpenAIError(w, http.StatusBadGateway, "api_error", "upstream backend unreachable")
				h.finishUsage(r, plan, model, backendStr, kind, OutcomeUpstreamError,
					newMissingAccounting(UsageMissingUpstreamError))
				return true
			}
			h.logger.Info("upstream transport error, retrying", "err", err.Error(), "backend", backendStr)
			h.Metrics.ObserveRetry(backendStr, "transport_error")
			return false
		}
		if useInjected && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) {
			resp.Body.Close()
			cancel()
			rejectedInjectionStatus = resp.StatusCode
			useInjected = false
			sentBody = bodyBytes
			continue
		}
		if rejectedInjectionStatus != 0 {
			if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnprocessableEntity {
				h.markInjectionUnsupported(backendStr)
				h.logger.Info("backend rejected stream usage injection; original body accepted",
					"backend", backendStr, "rejected_status", rejectedInjectionStatus,
					"status", resp.StatusCode)
			} else {
				h.logger.Info("original body also rejected after stream usage injection",
					"backend", backendStr, "status", resp.StatusCode)
			}
		}
		break
	}
	defer cancel()
	defer resp.Body.Close()

	if retryableStatus(resp.StatusCode) && !lastTry {
		h.probe(backend)
		h.Metrics.ObserveAttempt(model, backendStr, resp.StatusCode, false, 0)
		h.Metrics.ObserveRetry(backendStr, retryReasonForStatus(resp.StatusCode))
		h.logger.Info("upstream error status, retrying", "status", resp.StatusCode, "backend", backendStr)
		cancel()
		return false
	}

	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	tokenSuccess := resp.StatusCode >= 200 && resp.StatusCode < 300
	rawBody := newTTFTReader(resp.Body, start)
	var bodyReader io.Reader = rawBody
	var sse *sseUsageReader
	var jsonScan *jsonUsageScanner
	contentEncoding := strings.TrimSpace(strings.ToLower(resp.Header.Get("Content-Encoding")))
	parseableEncoding := contentEncoding == "" || contentEncoding == "identity"
	mediaType := responseMediaType(resp)
	if plan != nil && plan.eligible && tokenSuccess && parseableEncoding {
		switch {
		case mediaType == "text/event-stream":
			suppress := useInjected && plan.injected && !plan.clientRequestedUsage
			sse = newSSEUsageReader(rawBody, suppress, plan.endpoint == "/v1/responses")
			bodyReader = sse
		case isJSONMediaType(mediaType):
			jsonScan = newJSONUsageScanner()
			bodyReader = &usageTapReader{inner: rawBody, onBytes: jsonScan.Write}
		}
	}

	copyErr := streamBody(w, bodyReader)
	committed := resp.StatusCode < 400
	h.Metrics.ObserveAttempt(model, backendStr, resp.StatusCode, committed, time.Since(start).Seconds())
	if committed {
		if ttft, ok := rawBody.TTFT(); ok {
			h.Metrics.ObserveTTFT(model, backendStr, strconv.FormatBool(stream), ttft.Seconds())
		}
	}

	outcome := OutcomeCompleted
	if r.Context().Err() != nil {
		outcome = OutcomeClientDisconnected
	} else if copyErr != nil || resp.StatusCode >= 400 {
		outcome = OutcomeUpstreamError
	}

	var acct *TokenAccounting
	if plan != nil && plan.eligible {
		var jsonParseErr bool
		if outcome == OutcomeCompleted {
			if sse != nil {
				acct = sse.Usage()
			}
			if acct == nil && jsonScan != nil {
				acct, jsonParseErr = jsonScan.Result()
			}
		}
		if acct == nil {
			reason := UsageMissingNoUsage
			switch {
			case outcome == OutcomeClientDisconnected:
				reason = UsageMissingClientDisconnected
			case outcome == OutcomeUpstreamError:
				reason = UsageMissingUpstreamError
			case tokenSuccess && !parseableEncoding:
				reason = UsageMissingParseError
			case sse != nil:
				if sse.ParseError() {
					reason = UsageMissingParseError
				} else {
					reason = UsageMissingNoUsageChunk
				}
			case jsonScan != nil:
				if jsonParseErr {
					reason = UsageMissingParseError
				}
			case tokenSuccess:
				reason = UsageMissingParseError
			}
			acct = newMissingAccounting(reason)
		}
	}
	h.finishUsage(r, plan, model, backendStr, kind, outcome, acct)
	return true
}

func (h *Handler) finishUsage(r *http.Request, plan *usagePlan, model, backend, kind, outcome string, acct *TokenAccounting) {
	SetRequestOutcome(r.Context(), outcome)
	if plan == nil || !plan.eligible {
		return
	}
	if acct == nil {
		reason := UsageMissingUpstreamError
		if outcome == OutcomeClientDisconnected {
			reason = UsageMissingClientDisconnected
		}
		acct = newMissingAccounting(reason)
	}
	if acct.Source == UsageSourceBackend && acct.InputTokens != nil && acct.OutputTokens != nil &&
		acct.TotalTokens != nil && *acct.InputTokens+*acct.OutputTokens != *acct.TotalTokens {
		requestID := ""
		if info := reqInfoFrom(r.Context()); info != nil {
			requestID = info.requestID
		}
		h.logger.Warn("backend usage total mismatch",
			"request_id", requestID,
			"model", model,
			"backend", backend,
			"input_tokens", *acct.InputTokens,
			"output_tokens", *acct.OutputTokens,
			"total_tokens", *acct.TotalTokens)
	}
	SetRequestTokenAccounting(r.Context(), acct)
	h.Metrics.ObserveTokenUsage(model, backend, kind, acct)
}

// retryableStatus reports whether an upstream status is worth retrying
// on a peer: 5xx (backend broken), 429 (backend saturated), 404
// (model-placement drift — the model may be missing on this replica
// but present on a peer).
func retryableStatus(status int) bool {
	return status >= 500 ||
		status == http.StatusTooManyRequests ||
		status == http.StatusNotFound
}

func (h *Handler) probe(backend *url.URL) {
	if h.Health != nil {
		h.Health.Probe(backend)
	}
}

// loadRead exposes h.Load as the read-only Load interface for router
// re-picks during retry; returns nil if no tracker is wired up.
func (h *Handler) loadRead() Load {
	if h.Load == nil {
		return nil
	}
	return h.Load
}

// removeURL returns s with the first occurrence of u removed. Used by
// dispatch to narrow the retry set as attempts fail.
func removeURL(s []*url.URL, u *url.URL) []*url.URL {
	for i, x := range s {
		if x == u || x.String() == u.String() {
			return append(s[:i:i], s[i+1:]...)
		}
	}
	return s
}

// authProbeTTL bounds how long the proxy recalls the auth sidecar's /healthz
// result. Short enough to stay a faithful canary, long enough to collapse the
// connect-per-probe pattern into at most one upstream check per TTL window.
const authProbeTTL = 10 * time.Second

// authState mirrors the auth sidecar's /healthz result.
type authState struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// authProbe memoizes the auth service /healthz result so the proxy's own
// /healthz doesn't open a fresh loopback connection to the auth sidecar on
// every probe. Calls are serialized behind a mutex, so a burst of concurrent
// /healthz requests coalesce into a single upstream probe per TTL window
// rather than a stampede onto the sidecar.
type authProbe struct {
	url    string
	client *http.Client
	ttl    time.Duration

	mu     sync.Mutex
	result *authState
	at     time.Time
}

func newAuthProbe(url string, client *http.Client, ttl time.Duration) *authProbe {
	return &authProbe{url: url, client: client, ttl: ttl}
}

// Check returns the cached auth /healthz state, probing the sidecar only when
// the cache is empty or stale. A nil result means no auth check is configured
// (empty url).
func (p *authProbe) Check(r *http.Request) *authState {
	if p == nil || p.url == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.result != nil && time.Since(p.at) < p.ttl {
		return p.result
	}
	result := probeAuthHealth(r, p.url, p.client)
	p.result = result
	p.at = time.Now()
	return result
}

// authStatus returns the cached auth /healthz state for this handler's
// AuthHealthURL. The cache is built lazily on first use so it picks up the
// URL that main (or a test) assigns after constructing the Handler.
func (h *Handler) authStatus(r *http.Request) *authState {
	h.authOnce.Do(func() {
		h.authCache = newAuthProbe(h.AuthHealthURL, h.client, authProbeTTL)
	})
	return h.authCache.Check(r)
}

// writeHealthz writes a JSON summary of per-backend and per-model state.
//
// Model state is derived from its backends:
//   - healthy: at least one backend is healthy
//   - disabled: every backend is disabled (operator-acknowledged)
//   - unavailable: has backends, none healthy, not all disabled
//   - unknown: no check data yet
//
// Overall status is a rollup of model state (disabled models don't count
// as alerts): ok | degraded | down | unknown.
// writeHealthzNoop responds when a Handler has no HealthChecker
// (passthrough mode, or checks disabled). Proxy-itself-up is 200;
// a configured auth check can downgrade it to 503.
func writeHealthzNoop(w http.ResponseWriter, r *http.Request, auth *authState) {
	resp := struct {
		Status  string     `json:"status"`
		Message string     `json:"message"`
		Auth    *authState `json:"auth,omitempty"`
	}{
		Status:  "ok",
		Message: "health checks disabled",
	}
	status := http.StatusOK
	if auth != nil {
		resp.Auth = auth
		if auth.Status != "ok" {
			resp.Status = "down"
			status = http.StatusServiceUnavailable
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// probeAuthHealth probes the auth service's /healthz and returns a
// small map describing its state. The probe is given a short timeout
// so the proxy's own /healthz stays fast even when the auth service
// is unresponsive.
func probeAuthHealth(r *http.Request, authURL string, client *http.Client) *authState {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL, nil)
	if err != nil {
		return &authState{Status: "down", Error: "build request: " + err.Error()}
	}
	resp, err := client.Do(req)
	if err != nil {
		return &authState{Status: "down", Error: err.Error()}
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode != http.StatusOK {
		return &authState{Status: "down", Error: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	return &authState{Status: "ok"}
}

// servableModels returns the model names that should appear in
// /v1/models: those with at least one healthy backend, plus those
// whose state is still unknown (no check completed yet). Models that
// are operator-disabled or unavailable (no healthy backend) are
// excluded so clients don't pick a dead route.
func (h *Handler) servableModels() []string {
	all := h.router.Models()
	if h.Health == nil || h.Health.source == nil {
		return all
	}
	models := h.Health.source.Snapshot()
	snap := h.Health.Snapshot()
	out := make([]string, 0, len(all))
	for _, name := range all {
		if modelStateFromBackends(name, models[name], snap) == "healthy" {
			out = append(out, name)
			continue
		}
		// Also include unknown — we lack signal, let the client try.
		if modelStateFromBackends(name, models[name], snap) == "unknown" {
			out = append(out, name)
		}
	}
	return out
}
