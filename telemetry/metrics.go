package telemetry

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Registry is a small Prometheus text-format registry. It deliberately keeps
// labels bounded to prevent request data from becoming metric cardinality.
type Registry struct {
	mu           sync.Mutex
	collectors   []Collector
	counters     map[string]float64
	httpRequests map[httpRequestKey]httpRequestValues
	rpc          map[rpcRoute]*rpcSeries
	routing      map[rpcRoute]map[routingKey]uint64
}

type httpRequestKey struct {
	method string
	route  string
	status string
}

type httpRequestValues struct {
	requests      float64
	durationSum   float64
	durationCount float64
}

func NewRegistry() *Registry {
	return &Registry{
		counters:     make(map[string]float64),
		httpRequests: make(map[httpRequestKey]httpRequestValues),
	}
}

func (r *Registry) Inc(name string, labels map[string]string) {
	r.Add(name, labels, 1)
}

func (r *Registry) Add(name string, labels map[string]string, value float64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.counters[metricKey(name, labels)] += value
	r.mu.Unlock()
}

// Observe exports a Prometheus-compatible summary pair without retaining raw
// observations in memory.
func (r *Registry) Observe(name string, labels map[string]string, value float64) {
	r.Add(name+"_sum", labels, value)
	r.Add(name+"_count", labels, 1)
}

// ObserveHTTPRequest records the HTTP request counter and duration series using
// the fixed, bounded label set used by the HTTP middleware. Keeping this hot
// path specialized avoids allocating a labels map and sorting its keys for
// every request.
func (r *Registry) ObserveHTTPRequest(method, route, status string, durationSeconds float64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.httpRequests == nil {
		r.httpRequests = make(map[httpRequestKey]httpRequestValues)
	}
	key := httpRequestKey{method: method, route: route, status: status}
	values := r.httpRequests[key]
	values.requests++
	values.durationSum += durationSeconds
	values.durationCount++
	r.httpRequests[key] = values
	r.mu.Unlock()
}

// Collector provides a local snapshot keyed by complete Prometheus sample
// names including escaped labels. Snapshot must be safe for concurrent use.
type Collector interface {
	Snapshot() map[string]float64
}

// RegisterCollector adds a collector to future scrapes, including handlers
// created before registration. Matching sample keys are summed.
func (r *Registry) RegisterCollector(c Collector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.collectors = append(r.collectors, c)
}

func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if r == nil {
			return
		}
		r.mu.Lock()
		snapshot := make(map[string]float64, len(r.counters)+3*len(r.httpRequests))
		for key := range r.counters {
			snapshot[key] = r.counters[key]
		}
		httpSnapshot := make(map[httpRequestKey]httpRequestValues, len(r.httpRequests))
		for key := range r.httpRequests {
			httpSnapshot[key] = r.httpRequests[key]
		}
		rpcSnapshot := make(map[rpcRoute]rpcSeries, len(r.rpc))
		for key, series := range r.rpc {
			rpcSnapshot[key] = rpcSeries{inFlight: series.inFlight, outcomes: maps.Clone(series.outcomes)}
		}
		routing := make(map[rpcRoute]map[routingKey]uint64, len(r.routing))
		for route, counts := range r.routing {
			routing[route] = maps.Clone(counts)
		}
		collectors := slices.Clone(r.collectors)
		r.mu.Unlock()
		for _, collector := range collectors {
			for key, v := range collector.Snapshot() {
				snapshot[key] += v
			}
		}
		addRoutingMetrics(snapshot, routing)
		addRPCMetrics(snapshot, rpcSnapshot)
		for key, values := range httpSnapshot {
			labels := `method="` + escapeLabelValue(key.method) + `",route="` + escapeLabelValue(key.route) + `",status="` + escapeLabelValue(key.status) + `"`
			snapshot["wego_http_server_requests_total{"+labels+"}"] += values.requests
			snapshot["wego_http_server_request_duration_seconds_sum{"+labels+"}"] += values.durationSum
			snapshot["wego_http_server_request_duration_seconds_count{"+labels+"}"] += values.durationCount
		}

		keys := make([]string, 0, len(snapshot))
		for key := range snapshot {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			_, _ = fmt.Fprintf(w, "%s %g\n", key, snapshot[key])
		}
	})
}

func metricKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, key := range keys {
		pairs = append(pairs, key+`="`+escapeLabelValue(labels[key])+`"`)
	}
	return name + "{" + strings.Join(pairs, ",") + "}"
}

func escapeLabelValue(value string) string {
	return metricLabelEscaper.Replace(value)
}

var metricLabelEscaper = strings.NewReplacer("\\", "\\\\", `"`, `\"`, "\n", `\n`)
