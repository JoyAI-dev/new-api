package metrics

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Unresolved is the single overflow label for every request whose model
// could not be resolved to a model served by an enabled channel. Client
// supplied model strings must never become label values.
const Unresolved = "unresolved"

// Registry is a dedicated registry: no default Go/process collectors, only
// the four metrics below. Served via promhttp.HandlerFor(Registry).
var Registry = prometheus.NewRegistry()

var (
	activeConnections = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "newapi_http_active_connections",
		Help: "HTTP requests currently in flight on the relay router. Includes all relay-router requests (generation and non-generation); this global count does NOT equal the sum of newapi_model_in_flight over models.",
	})
	modelInFlight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "newapi_model_in_flight",
		Help: "Relay generation requests currently in flight per resolved model. Only requests whose model survived channel resolution (served by an enabled channel) get a real model label; all others use the unresolved bucket. Unlike newapi_http_active_connections, this excludes non-generation relay requests.",
	}, []string{"model"})
	relayRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "newapi_relay_requests_total",
		Help: "Completed relay generation requests per resolved model and outcome (success|error), using the same outcome classification as perf_metrics sampling. Asynchronous task-plugin submissions are counted in newapi_http_active_connections only, not here.",
	}, []string{"model", "outcome"})
	relayOutputTokens = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "newapi_relay_output_tokens_total",
		Help: "Total output tokens of completed relay generation requests per resolved model (PerformanceOutputTokens). Same count boundary as newapi_relay_requests_total.",
	}, []string{"model"})
)

func init() {
	Registry.MustRegister(activeConnections, modelInFlight, relayRequests, relayOutputTokens)
}

// LabelFor is the ONE label function used by every metric and the admin
// endpoint. It returns raw only when resolved reports that raw survived
// channel resolution (an enabled channel serves it); anything else —
// invalid models, client garbage, empty or high-cardinality strings —
// maps to the fixed Unresolved bucket.
func LabelFor(raw string, resolved bool) string {
	if !resolved || raw == "" || len(raw) > 256 || strings.ContainsAny(raw, "\x00\n\r\t\"\\") {
		return Unresolved
	}
	return raw
}

// IncActiveConnections / DecActiveConnections bracket relay-router HTTP
// handling (see middleware.StatsMiddleware). Dec must run exactly once per
// Inc, including on panic and client cancellation.
var globalActive int64

func IncActiveConnections() {
	atomic.AddInt64(&globalActive, 1)
	activeConnections.Inc()
}
func DecActiveConnections() {
	atomic.AddInt64(&globalActive, -1)
	activeConnections.Dec()
}
func ActiveConnections() int64 { return atomic.LoadInt64(&globalActive) }

// ModelState is the per-model snapshot for the admin endpoint and tests.
type ModelState struct {
	Model             string `json:"model"`
	InFlight          int64  `json:"in_flight"`
	RequestsSuccess   int64  `json:"requests_success"`
	RequestsError     int64  `json:"requests_error"`
	OutputTokensTotal int64  `json:"output_tokens_total"`
}

type counters struct {
	success     int64
	err         int64
	outputToken int64
}

var (
	mu       sync.Mutex
	inFlight = map[string]int64{}
	totals   = map[string]*counters{}
)

func IncModelInFlight(label string) {
	mu.Lock()
	inFlight[label]++
	mu.Unlock()
	modelInFlight.WithLabelValues(label).Inc()
}

func DecModelInFlight(label string) {
	mu.Lock()
	decremented := false
	if inFlight[label] > 0 {
		inFlight[label]--
		decremented = true
		if inFlight[label] == 0 {
			delete(inFlight, label)
		}
	}
	mu.Unlock()
	if decremented {
		modelInFlight.WithLabelValues(label).Dec()
	}
}

// RecordRequest records one completed relay generation request. outcome must
// be "success" or "error"; other values are ignored.
func RecordRequest(label, outcome string, outputTokens int64) {
	if outcome != "success" && outcome != "error" {
		return
	}
	mu.Lock()
	c := totals[label]
	if c == nil {
		c = &counters{}
		totals[label] = c
	}
	if outcome == "success" {
		c.success++
	} else {
		c.err++
	}
	if outputTokens > 0 {
		c.outputToken += outputTokens
	}
	mu.Unlock()
	relayRequests.WithLabelValues(label, outcome).Inc()
	if outputTokens > 0 {
		relayOutputTokens.WithLabelValues(label).Add(float64(outputTokens))
	}
}

// Snapshot returns per-model state sorted by in_flight descending, then name.
// The unresolved row is included only when it has any non-zero value.
func Snapshot() []ModelState {
	mu.Lock()
	defer mu.Unlock()
	names := map[string]struct{}{}
	for k := range inFlight {
		names[k] = struct{}{}
	}
	for k := range totals {
		names[k] = struct{}{}
	}
	out := make([]ModelState, 0, len(names))
	for name := range names {
		s := ModelState{Model: name, InFlight: inFlight[name]}
		if c := totals[name]; c != nil {
			s.RequestsSuccess, s.RequestsError, s.OutputTokensTotal = c.success, c.err, c.outputToken
		}
		if s.InFlight == 0 && s.RequestsSuccess == 0 && s.RequestsError == 0 && s.OutputTokensTotal == 0 {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].InFlight != out[j].InFlight {
			return out[i].InFlight > out[j].InFlight
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// Handler serves only this package's Registry.
func Handler() http.Handler {
	return promhttp.HandlerFor(Registry, promhttp.HandlerOpts{})
}

// NewServer builds the metrics-only HTTP server. The caller serves it in a
// goroutine and logs bind errors; the main server is unaffected.
func NewServer(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", Handler())
	return &http.Server{Addr: addr, Handler: mux}
}
