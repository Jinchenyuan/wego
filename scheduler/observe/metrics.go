package observe

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Jinchenyuan/wego/scheduler"
)

const maxLabels = 1024

type labels struct {
	service, namespace, taskType, operation, result string
}

type series struct {
	name   string
	labels *labels
}

var overflow = &labels{service: "_other", namespace: "_other", taskType: "_other"}

// Registry stores local measurements. Scrapes never access the task store.
type Registry struct {
	mu     sync.Mutex
	keys   map[labels]*labels
	values map[series]float64
}

// NewRegistry returns an empty registry suitable for sharing across services.
func NewRegistry() *Registry {
	return &Registry{keys: make(map[labels]*labels), values: make(map[series]float64)}
}

// Reserve one label combination for overflow. Last-value gauges from
// unrelated stores must never overwrite one another in that bucket.
func (r *Registry) bounded(key labels) *labels {
	if p := r.keys[key]; p != nil {
		return p
	}
	if len(r.keys) >= maxLabels-1 || key == *overflow {
		return overflow
	}
	for _, v := range []string{key.service, key.namespace, key.taskType, key.operation, key.result} {
		if len(v) > 128 || !utf8.ValidString(v) {
			return overflow
		}
	}
	p := &labels{strings.Clone(key.service), strings.Clone(key.namespace), strings.Clone(key.taskType), strings.Clone(key.operation), strings.Clone(key.result)}
	r.keys[*p] = p
	return p
}

func operation(op string) string {
	switch op {
	case "ping", "claim", "handle", "complete", "retry", "fail", "release", "extend", "finish":
		return op
	default:
		return "_other"
	}
}

// Observe is safe for concurrent calls. It never retains application errors.
func (r *Registry) Observe(e scheduler.Event) {
	key := labels{service: e.Service, namespace: e.Namespace, taskType: e.TaskType}
	result := outcome(e.Err)
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.values
	switch e.Kind {
	case scheduler.EventSchedule:
		key.result = result
		k := r.bounded(key)
		v[series{"scheduled_total", k}]++
		v[series{"schedule_duration_seconds_count", k}]++
		v[series{"schedule_duration_seconds_sum", k}] += e.Duration.Seconds()
	case scheduler.EventClaim:
		key.result = result
		k := r.bounded(key)
		v[series{"claims_total", k}]++
		v[series{"claimed_tasks_total", k}] += float64(e.Count)
		v[series{"claim_duration_seconds_count", k}]++
		v[series{"claim_duration_seconds_sum", k}] += e.Duration.Seconds()
	case scheduler.EventExecutionStart:
		k := r.bounded(key)
		v[series{"in_flight", k}]++
		v[series{"execution_delay_seconds_count", k}]++
		v[series{"execution_delay_seconds_sum", k}] += e.Delay.Seconds()
	case scheduler.EventExecutionEnd:
		v[series{"in_flight", r.bounded(key)}]--
		key.result = result
		k := r.bounded(key)
		v[series{"executions_total", k}]++
		v[series{"handler_duration_seconds_count", k}]++
		v[series{"handler_duration_seconds_sum", k}] += e.Duration.Seconds()
	case scheduler.EventSettlement:
		if e.Err == nil {
			switch e.Operation {
			case "retry":
				v[series{"retries_total", r.bounded(key)}]++
			case "fail":
				v[series{"failures_total", r.bounded(key)}]++
			}
		}
		key.operation, key.result = operation(e.Operation), result
		v[series{"settlements_total", r.bounded(key)}]++
	case scheduler.EventLeaseExtension:
		key.result = result
		k := r.bounded(key)
		v[series{"lease_extensions_total", k}]++
		v[series{"lease_extension_duration_seconds_count", k}]++
		v[series{"lease_extension_duration_seconds_sum", k}] += e.Duration.Seconds()
	case scheduler.EventRuntimeError:
		key.operation, key.result = operation(e.Operation), result
		v[series{"runtime_errors_total", r.bounded(key)}]++
	case scheduler.EventStoreStats:
		k := r.bounded(key)
		if e.Err != nil {
			v[series{"stats_collection_errors_total", k}]++
			return
		}
		if k == overflow {
			return
		}
		v[series{"store_pending", k}] = float64(e.Stats.Pending)
		v[series{"store_due", k}] = float64(e.Stats.Due)
		v[series{"store_scheduled", k}] = float64(e.Stats.Scheduled)
		v[series{"store_running", k}] = float64(e.Stats.Running)
		v[series{"store_expired", k}] = float64(e.Stats.Expired)
		v[series{"store_oldest_due_delay_seconds", k}] = e.Stats.OldestDueDelay.Seconds()
		v[series{"stats_last_success_timestamp_seconds", k}] = float64(time.Now().Unix())
	}
	// Count ownership loss at its source, never again at runtime reporting.
	if (e.Kind == scheduler.EventSettlement || e.Kind == scheduler.EventLeaseExtension) && errors.Is(e.Err, scheduler.ErrLeaseLost) {
		key.operation, key.result = "", ""
		v[series{"lease_lost_total", r.bounded(key)}]++
	}
}

var escape = strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\"", "\\\"")

func (s series) label() string {
	k := s.labels
	key := "wego_scheduler_" + s.name + "{service=\"" + escape.Replace(k.service) + "\",namespace=\"" + escape.Replace(k.namespace) + "\""
	if k.taskType != "" {
		key += ",task_type=\"" + escape.Replace(k.taskType) + "\""
	}
	if k.operation != "" {
		key += ",operation=\"" + escape.Replace(k.operation) + "\""
	}
	if k.result != "" {
		key += ",result=\"" + k.result + "\""
	}
	return key + "}"
}

// Snapshot returns a caller-owned map of Prometheus sample keys and values.
// Formatting happens outside the event lock.
func (r *Registry) Snapshot() map[string]float64 {
	r.mu.Lock()
	snapshot := maps.Clone(r.values)
	r.mu.Unlock()
	values := make(map[string]float64, len(snapshot))
	for k, v := range snapshot {
		values[k.label()] = v
	}
	return values
}

// Handler serves a Prometheus text snapshot without contacting the store.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		snapshot := r.Snapshot()
		lines := make([]string, 0, len(snapshot))
		for k, v := range snapshot {
			lines = append(lines, k+" "+strconv.FormatFloat(v, 'g', -1, 64))
		}
		slices.Sort(lines)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		for _, line := range lines {
			fmt.Fprintln(w, line)
		}
	})
}
