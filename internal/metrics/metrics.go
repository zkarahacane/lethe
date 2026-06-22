// Package metrics provides the gateway's Prometheus instrumentation behind a
// small, consumer-agnostic Recorder interface so the hot path stays clean and
// the metric implementation stays swappable.
//
// Design:
//   - Recorder is the narrow interface the gateway / cache / mapping hooks call.
//     It is satisfied by *Prometheus (real) and by Nop() (no-op). When metrics
//     are disabled (LETHE_METRICS_ADDR unset) the gateway holds a Nop recorder,
//     so the instrumentation calls compile away to cheap no-ops and default
//     behaviour is byte-identical.
//   - The Prometheus implementation registers its collectors into a private
//     *prometheus.Registry (NOT the global default) so repeated construction in
//     tests never panics on duplicate registration, and so /metrics exposes
//     exactly Lethe's series plus the Go/process collectors.
//
// LABEL CARDINALITY + SECRET-SAFETY DISCIPLINE (SACRED INVARIANT):
//
//	No label value here is high-cardinality or sensitive. Concretely:
//	  - path_kind is a CLOSED enum {clone_info_refs, upload_pack, receive_pack,
//	    healthz, readyz, metrics, other} derived from the request shape, NEVER the
//	    raw URL/repo path (which could embed a tenant slug or repo name).
//	  - method is the HTTP verb; code is the numeric status — both bounded.
//	  - direction ∈ {anonymize, deanonymize}; result ∈ {ok, error}; op ∈
//	    {get, getreverse, put} — all closed enums.
//	  - tenant_id, where used, is an opaque UUID (engine.Registry keys), bounded
//	    by the number of tenants — and is applied ONLY to pipeline runs, never to
//	    per-HTTP-request series, to keep cardinality linear in tenants not requests.
//	NEVER added as a label value: raw upstream URLs, repo paths, PATs, token
//	hashes, LETHE_SECRET / derived tenant secrets, PGPASSWORD, user emails.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Recorder is the consumer-agnostic metrics sink the gateway hot path calls.
// All methods MUST be safe for concurrent use and cheap enough to call on every
// request. The no-op implementation (Nop) lets callers hold a non-nil Recorder
// unconditionally and avoid nil checks on the hot path.
type Recorder interface {
	// ObserveHTTP records one completed HTTP request: its path_kind (a closed
	// enum, never the raw URL), method, status code, and wall duration in
	// seconds.
	ObserveHTTP(pathKind, method string, code int, durationSeconds float64)

	// ObservePipeline records one anonymize/deanonymize pipeline run: direction
	// ∈ {anonymize, deanonymize}, result ∈ {ok, error}, opaque tenantID ("" for
	// the single-tenant path), and wall duration in seconds.
	ObservePipeline(direction, result, tenantID string, durationSeconds float64)

	// IncCacheRefresh records a cache refresh outcome: result ∈ {ok, error}.
	IncCacheRefresh(result string)

	// IncMappingOp records one mapping-store operation: op ∈ {get, getreverse,
	// put}, result ∈ {ok, error}.
	IncMappingOp(op, result string)
}

// Direction / result / op enum values — exported so callers reference the
// constant rather than a bare string literal, keeping label values consistent.
const (
	DirectionAnonymize   = "anonymize"
	DirectionDeanonymize = "deanonymize"

	ResultOK    = "ok"
	ResultError = "error"

	OpGet        = "get"
	OpGetReverse = "getreverse"
	OpPut        = "put"
)

// Prometheus is the prometheus/client_golang-backed Recorder. Construct it with
// New; expose its registry via Registry() to mount on the ops listener.
type Prometheus struct {
	reg *prometheus.Registry

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec

	pipelineRuns     *prometheus.CounterVec
	pipelineDuration *prometheus.HistogramVec

	cacheRefresh *prometheus.CounterVec
	mappingOps   *prometheus.CounterVec
}

// New builds a Prometheus recorder with all Lethe collectors registered into a
// fresh private registry (plus the standard Go runtime + process collectors).
// Using a private registry — not prometheus.DefaultRegisterer — keeps test
// reconstruction panic-free and scopes /metrics to exactly Lethe's series.
func New() *Prometheus {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	p := &Prometheus{
		reg: reg,
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "lethe_http_requests_total",
			Help: "Total gateway HTTP requests by path_kind (closed enum, not raw URL), method, and status code.",
		}, []string{"path_kind", "method", "code"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "lethe_http_request_duration_seconds",
			Help:    "Gateway HTTP request duration in seconds by path_kind and method.",
			Buckets: prometheus.DefBuckets,
		}, []string{"path_kind", "method"}),
		pipelineRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "lethe_pipeline_runs_total",
			Help: "Anonymize/deanonymize pipeline runs by direction, result, and opaque tenant_id.",
		}, []string{"direction", "result", "tenant_id"}),
		pipelineDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "lethe_pipeline_duration_seconds",
			Help:    "Anonymize/deanonymize pipeline duration in seconds by direction.",
			Buckets: []float64{0.1, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"direction"}),
		cacheRefresh: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "lethe_cache_refresh_total",
			Help: "On-disk bare-repo cache refresh outcomes by result.",
		}, []string{"result"}),
		mappingOps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "lethe_mapping_store_ops_total",
			Help: "Mapping-store operations by op (get/getreverse/put) and result.",
		}, []string{"op", "result"}),
	}
	reg.MustRegister(
		p.httpRequests,
		p.httpDuration,
		p.pipelineRuns,
		p.pipelineDuration,
		p.cacheRefresh,
		p.mappingOps,
	)
	return p
}

// Registry returns the underlying *prometheus.Registry so callers can mount it
// with promhttp.HandlerFor and register additional collectors (e.g. the pgxpool
// stats collector wired in main.go).
func (p *Prometheus) Registry() *prometheus.Registry { return p.reg }

// ObserveHTTP implements Recorder.
func (p *Prometheus) ObserveHTTP(pathKind, method string, code int, durationSeconds float64) {
	p.httpRequests.WithLabelValues(pathKind, method, statusLabel(code)).Inc()
	p.httpDuration.WithLabelValues(pathKind, method).Observe(durationSeconds)
}

// ObservePipeline implements Recorder.
func (p *Prometheus) ObservePipeline(direction, result, tenantID string, durationSeconds float64) {
	p.pipelineRuns.WithLabelValues(direction, result, tenantID).Inc()
	p.pipelineDuration.WithLabelValues(direction).Observe(durationSeconds)
}

// IncCacheRefresh implements Recorder.
func (p *Prometheus) IncCacheRefresh(result string) {
	p.cacheRefresh.WithLabelValues(result).Inc()
}

// IncMappingOp implements Recorder.
func (p *Prometheus) IncMappingOp(op, result string) {
	p.mappingOps.WithLabelValues(op, result).Inc()
}

// statusLabel renders an HTTP status code as its decimal string. Kept as a
// helper so a future "bucket to class" decision (2xx/4xx/5xx) lives in one place;
// the raw code is bounded enough (a small fixed set of statuses the gateway
// emits) that full codes are acceptable cardinality.
func statusLabel(code int) string {
	switch code {
	case 200:
		return "200"
	case 401:
		return "401"
	case 403:
		return "403"
	case 404:
		return "404"
	case 500:
		return "500"
	case 502:
		return "502"
	case 503:
		return "503"
	default:
		return itoa(code)
	}
}

// itoa is a tiny int-to-string for the uncommon status codes not in the switch
// above. Avoids importing strconv for one call on a cold path.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
