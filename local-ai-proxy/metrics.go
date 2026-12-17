package main

import (
	"net/http"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics bundles all Prometheus collectors exported by the proxy.
// A nil *Metrics means "metrics disabled"; all record methods are
// no-ops in that case so hot paths don't branch on the flag.
type Metrics struct {
	registry *prometheus.Registry

	requests     *prometheus.CounterVec
	duration     *prometheus.HistogramVec
	ttft         *prometheus.HistogramVec
	retries      *prometheus.CounterVec
	inflight     *prometheus.GaugeVec
	backendUp    *prometheus.GaugeVec
	backendState *prometheus.GaugeVec
	routeErrors  *prometheus.CounterVec
	affinity     *prometheus.CounterVec
	userRejected *prometheus.CounterVec
	queueDepth   *prometheus.GaugeVec
	queueWait    *prometheus.HistogramVec
	inputTokens  *prometheus.CounterVec
	cachedTokens *prometheus.CounterVec
	outputTokens *prometheus.CounterVec
	reasoningTok *prometheus.CounterVec
	usageReqs    *prometheus.CounterVec
	usageMissing *prometheus.CounterVec

	modelHealthy *prometheus.GaugeVec
	modelEnabled *prometheus.GaugeVec
	modelTotal   *prometheus.GaugeVec
}

// backendStateLabels enumerates the possible state label values so we
// can clear the previous value when a backend transitions.
var backendStateLabels = []string{"healthy", "down", "disabled", "unknown"}

// NewMetrics builds a registry with the proxy's collectors plus the
// standard Go/process collectors. Returning *Metrics (not a handler)
// lets callers register gauges whose current value is computed at
// scrape time (e.g. in-flight counts).
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		prometheus.NewGoCollector(),
		prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		registry: reg,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_requests_total",
			Help: "Total upstream attempts by model, backend, and HTTP status (or 'transport_error').",
		}, []string{"model", "backend", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "local_ai_proxy_request_duration_seconds",
			Help:    "Duration of successfully-committed requests (from handler entry to response write completion). Dominated by output length; pair with ttft for responsiveness.",
			Buckets: []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"model", "backend"}),
		ttft: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "local_ai_proxy_ttft_seconds",
			Help:    "Time from handler entry to first body byte from the upstream. For streaming requests this is time-to-first-token; for non-streaming requests it equals total request duration (backend buffers until done).",
			Buckets: []float64{.025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
		}, []string{"model", "backend", "stream"}),
		retries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_retries_total",
			Help: "Failed attempts that triggered a fail-over to another backend.",
		}, []string{"backend", "reason"}),
		inflight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "local_ai_proxy_inflight",
			Help: "Requests currently in flight to each backend.",
		}, []string{"backend"}),
		backendUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "local_ai_proxy_backend_healthy",
			Help: "1 if the backend's last health check succeeded, 0 otherwise (disabled backends also report 0). Use backend_state for three-way state.",
		}, []string{"backend"}),
		backendState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "local_ai_proxy_backend_state",
			Help: "One time series per (backend, state). Value is 1 for the current state, 0 for the others. State values: healthy, down, disabled, unknown.",
		}, []string{"backend", "state"}),
		routeErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_route_errors_total",
			Help: "Requests rejected by the router before any upstream dispatch.",
		}, []string{"reason"}),
		affinity: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_affinity_total",
			Help: "Conversation-keyed requests by outcome: pinned to the backend owning the conversation, or rebalanced to the least-loaded one because the pinned backend was busy.",
		}, []string{"result"}),
		userRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_user_concurrency_rejected_total",
			Help: "Requests rejected with 429 because the caller's wait queue for that model was full.",
		}, []string{"model"}),
		queueDepth: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "local_ai_proxy_user_concurrency_queued",
			Help: "Requests currently waiting for a per-user, per-model concurrency slot.",
		}, []string{"model"}),
		queueWait: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "local_ai_proxy_user_concurrency_wait_seconds",
			Help:    "Time a request spent queued for a per-user, per-model concurrency slot before being admitted.",
			Buckets: []float64{.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"model"}),
		inputTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_input_tokens_total",
			Help: "Backend-reported prompt/input tokens from authoritative usage objects.",
		}, []string{"model", "backend", "backend_kind"}),
		cachedTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_cached_input_tokens_total",
			Help: "Backend-reported cached input tokens (only incremented when the backend reports cached tokens).",
		}, []string{"model", "backend", "backend_kind"}),
		outputTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_output_tokens_total",
			Help: "Backend-reported completion/output tokens from authoritative usage objects.",
		}, []string{"model", "backend", "backend_kind"}),
		reasoningTok: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_reasoning_output_tokens_total",
			Help: "Backend-reported reasoning output tokens (only incremented when the backend reports them).",
		}, []string{"model", "backend", "backend_kind"}),
		usageReqs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_usage_requests_total",
			Help: "Token-eligible requests by whether authoritative backend usage was reported or missing.",
		}, []string{"model", "backend", "backend_kind", "result"}),
		usageMissing: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "local_ai_proxy_usage_missing_total",
			Help: "Token-eligible requests with missing authoritative usage, by reason.",
		}, []string{"model", "backend", "backend_kind", "reason"}),
		modelHealthy: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "local_ai_proxy_model_healthy_backends",
			Help: "Number of currently-healthy backends serving each model.",
		}, []string{"model"}),
		modelEnabled: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "local_ai_proxy_model_enabled_backends",
			Help: "Number of non-disabled backends serving each model (healthy + down + unknown). A model with model_healthy_backends == 0 and model_enabled_backends > 0 is alertable.",
		}, []string{"model"}),
		modelTotal: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "local_ai_proxy_model_total_backends",
			Help: "Number of backends configured for each model (healthy + down + disabled + unknown).",
		}, []string{"model"}),
	}
	reg.MustRegister(m.requests, m.duration, m.ttft, m.retries, m.inflight, m.backendUp, m.backendState, m.routeErrors, m.affinity, m.userRejected, m.queueDepth, m.queueWait, m.inputTokens, m.cachedTokens, m.outputTokens, m.reasoningTok, m.usageReqs, m.usageMissing, m.modelHealthy, m.modelEnabled, m.modelTotal)
	return m
}

// Handler returns the /metrics HTTP handler.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{Registry: m.registry})
}

// ObserveAttempt records one upstream attempt: the HTTP status returned
// (or "transport_error"), plus the duration (used only when the
// response was successfully committed to the client).
func (m *Metrics) ObserveAttempt(model, backend string, status int, committed bool, seconds float64) {
	if m == nil {
		return
	}
	statusLabel := "transport_error"
	if status > 0 {
		statusLabel = strconv.Itoa(status)
	}
	m.requests.WithLabelValues(model, backend, statusLabel).Inc()
	if committed {
		m.duration.WithLabelValues(model, backend).Observe(seconds)
	}
}

// ObserveTTFT records the time-to-first-token observation. stream is
// "true" or "false" (based on the request body's "stream" field) so
// dashboards can filter — the metric only means "first token" for
// streaming requests; for non-streaming it's the full duration.
func (m *Metrics) ObserveTTFT(model, backend, stream string, seconds float64) {
	if m == nil {
		return
	}
	m.ttft.WithLabelValues(model, backend, stream).Observe(seconds)
}

// ObserveRetry increments the retry counter when a request fails over
// from backend → another backend. reason is one of:
// "transport_error", "http_404", "http_429", "http_5xx".
func (m *Metrics) ObserveRetry(backend, reason string) {
	if m == nil {
		return
	}
	m.retries.WithLabelValues(backend, reason).Inc()
}

// ObserveRouteError increments the router-reject counter. reason is
// one of the stable strings in routeErrorReason* below.
func (m *Metrics) ObserveRouteError(reason string) {
	if m == nil {
		return
	}
	m.routeErrors.WithLabelValues(reason).Inc()
}

// ObserveAffinity records how conversation stickiness resolved a
// request: AffinityPinned or AffinityRebalanced.
func (m *Metrics) ObserveAffinity(result string) {
	if m == nil {
		return
	}
	m.affinity.WithLabelValues(result).Inc()
}

// ObserveUserConcurrencyReject increments the counter for requests
// turned away by the per-(user, model) in-flight cap. model is the
// model the request was routed to; the user identity stays in the
// access log rather than a metric label.
func (m *Metrics) ObserveUserConcurrencyReject(model string) {
	if m == nil {
		return
	}
	m.userRejected.WithLabelValues(model).Inc()
}

// QueueInc and QueueDec maintain the per-model wait-queue depth gauge.
// They implement QueueObserver for UserModelLimiter.
func (m *Metrics) QueueInc(model string) {
	if m == nil {
		return
	}
	m.queueDepth.WithLabelValues(model).Inc()
}

func (m *Metrics) QueueDec(model string) {
	if m == nil {
		return
	}
	m.queueDepth.WithLabelValues(model).Dec()
}

// ObserveUserQueueWait records how long a request waited for a
// per-(user, model) slot before being admitted.
func (m *Metrics) ObserveUserQueueWait(model string, seconds float64) {
	if m == nil {
		return
	}
	m.queueWait.WithLabelValues(model).Observe(seconds)
}

// ObserveTokenUsage records one token-eligible request. Missing usage
// increments the request/result counters and the reason counter without
// contributing token totals.
func (m *Metrics) ObserveTokenUsage(model, backend, kind string, acct *TokenAccounting) {
	if m == nil || acct == nil || !acct.Eligible {
		return
	}
	kind = normalizeBackendKind(kind)
	if acct.Source == UsageSourceBackend {
		m.usageReqs.WithLabelValues(model, backend, kind, "reported").Inc()
		if acct.InputTokens != nil {
			m.inputTokens.WithLabelValues(model, backend, kind).Add(float64(*acct.InputTokens))
		}
		if acct.CachedInputTokens != nil {
			m.cachedTokens.WithLabelValues(model, backend, kind).Add(float64(*acct.CachedInputTokens))
		}
		if acct.OutputTokens != nil {
			m.outputTokens.WithLabelValues(model, backend, kind).Add(float64(*acct.OutputTokens))
		}
		if acct.ReasoningOutputTokens != nil {
			m.reasoningTok.WithLabelValues(model, backend, kind).Add(float64(*acct.ReasoningOutputTokens))
		}
		return
	}
	m.usageReqs.WithLabelValues(model, backend, kind, "missing").Inc()
	reason := UsageMissingUpstreamError
	if acct.MissingReason != nil && *acct.MissingReason != "" {
		reason = *acct.MissingReason
	}
	m.usageMissing.WithLabelValues(model, backend, kind, reason).Inc()
}

// SetBackendState updates both the 0/1 healthy gauge (for simple
// alerts) and the labeled state gauge. state must be one of
// "healthy", "down", "disabled", "unknown".
func (m *Metrics) SetBackendState(backend, state string) {
	if m == nil {
		return
	}
	up := 0.0
	if state == "healthy" {
		up = 1
	}
	m.backendUp.WithLabelValues(backend).Set(up)
	for _, s := range backendStateLabels {
		v := 0.0
		if s == state {
			v = 1
		}
		m.backendState.WithLabelValues(backend, s).Set(v)
	}
}

// DeleteBackend clears the per-backend health series for a backend that
// has left the config. Without this the last-written value (e.g. down=1)
// lingers in the registry forever, keeping InferenceBackendDown firing
// for a backend no model references anymore. Counters/in-flight series
// are request-owned and left alone.
func (m *Metrics) DeleteBackend(backend string) {
	if m == nil {
		return
	}
	m.backendUp.DeleteLabelValues(backend)
	for _, s := range backendStateLabels {
		m.backendState.DeleteLabelValues(backend, s)
	}
}

// SetModelBackends replaces the per-model backend counts with the
// given snapshot. Models no longer present are cleared so stale
// series don't linger after a config reload removes a model.
func (m *Metrics) SetModelBackends(counts map[string]struct{ healthy, enabled, total int }) {
	if m == nil {
		return
	}
	m.modelHealthy.Reset()
	m.modelEnabled.Reset()
	m.modelTotal.Reset()
	for model, c := range counts {
		m.modelHealthy.WithLabelValues(model).Set(float64(c.healthy))
		m.modelEnabled.WithLabelValues(model).Set(float64(c.enabled))
		m.modelTotal.WithLabelValues(model).Set(float64(c.total))
	}
}

// SetInflight updates the in-flight gauge for a backend. Called by
// the handler each time the LoadCounter changes.
func (m *Metrics) SetInflight(backend string, count int64) {
	if m == nil {
		return
	}
	m.inflight.WithLabelValues(backend).Set(float64(count))
}

// Stable reason strings for ObserveRouteError — avoids typos drifting
// across callsites and keeps label cardinality bounded.
const (
	RouteErrUnknownModel   = "unknown_model"
	RouteErrSuperseded     = "superseded_model"
	RouteErrNoHealthy      = "no_healthy_backend"
	RouteErrInvalidRequest = "invalid_request"
	RouteErrBodyTooLarge   = "body_too_large"
	RouteErrACLDenied      = "acl_denied"
)
