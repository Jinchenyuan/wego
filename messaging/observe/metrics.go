package observe

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Jinchenyuan/wego/messaging"
)

const maxRoutes = 1024

type route struct {
	service, topic, group string
}

var overflowRoute = &route{"_other", "_other", "_other"}

// Intern each route once so increments only hash one pointer for the route.
type series struct {
	*route
	name, operation, result string
}

// Registry stores process-local measurements. Use one registry across
// services to expose them through a single HTTP handler.
type Registry struct {
	mu     sync.Mutex
	routes map[route]*route
	values map[series]float64
}

// NewRegistry creates an empty registry without starting workers.
func NewRegistry() *Registry {
	return &Registry{routes: make(map[route]*route), values: make(map[series]float64)}
}

func (r *Registry) bounded(key route) (*route, bool) {
	if stored, ok := r.routes[key]; ok {
		return stored, true
	}
	if len(r.routes) >= maxRoutes || len(key.service) > 128 || len(key.topic) > 128 || len(key.group) > 128 ||
		!utf8.ValidString(key.service) || !utf8.ValidString(key.topic) || !utf8.ValidString(key.group) {
		return overflowRoute, false
	}
	// Avoid retaining large backing strings through substrings.
	stored := &route{strings.Clone(key.service), strings.Clone(key.topic), strings.Clone(key.group)}
	if *stored == *overflowRoute {
		stored = overflowRoute
	}
	r.routes[*stored] = stored
	return stored, true
}

func operation(name string) string {
	switch name {
	case "subscribe", "close", "receive", "validate", "handle", "ack", "retry", "dead_letter", "extend", "finish":
		return name
	default:
		return "_other"
	}
}

// Observe updates bounded series. No delivery identifiers or raw errors are
// retained. Failed collections preserve the last successful snapshot.
func (r *Registry) Observe(e messaging.Event) {
	status := outcome(e.Err)
	r.mu.Lock()
	defer r.mu.Unlock()
	key, exact := r.bounded(route{e.Service, e.Topic, e.Group})
	values := r.values
	switch e.Kind {
	case messaging.EventPublish:
		values[series{key, "published_total", "", status}]++
		values[series{key, "publish_duration_seconds_count", "", status}]++
		values[series{key, "publish_duration_seconds_sum", "", status}] += e.Duration.Seconds()
	case messaging.EventReceive:
		values[series{key, "receive_duration_seconds_count", "", status}]++
		values[series{key, "receive_duration_seconds_sum", "", status}] += e.Duration.Seconds()
	case messaging.EventDeliveryStart:
		values[series{key, "in_flight", "", ""}]++
		values[series{key, "delivery_delay_seconds_count", "", ""}]++
		values[series{key, "delivery_delay_seconds_sum", "", ""}] += e.Delay.Seconds()
	case messaging.EventDeliveryEnd:
		values[series{key, "in_flight", "", ""}]--
		values[series{key, "deliveries_total", "", status}]++
		values[series{key, "handler_duration_seconds_count", "", status}]++
		values[series{key, "handler_duration_seconds_sum", "", status}] += e.Duration.Seconds()
	case messaging.EventSettlement:
		values[series{key, "settlements_total", operation(e.Operation), status}]++
		if e.Err == nil {
			switch e.Operation {
			case "retry":
				values[series{key, "retries_total", "", ""}]++
			case "dead_letter":
				values[series{key, "dead_letters_total", "", ""}]++
			}
		}
	case messaging.EventLeaseExtension:
		values[series{key, "lease_extensions_total", "", status}]++
	case messaging.EventRuntimeError:
		values[series{key, "runtime_errors_total", operation(e.Operation), status}]++
	case messaging.EventGroupStats:
		if e.Err != nil {
			values[series{key, "stats_collection_errors_total", "", ""}]++
			return
		}
		if !exact {
			// Unrelated group snapshots cannot share a last-value gauge.
			return
		}
		lag := series{key, "group_lag", "", ""}
		if e.Stats.Lag < 0 {
			delete(values, lag)
		} else {
			values[lag] = float64(e.Stats.Lag)
		}
		values[series{key, "group_pending", "", ""}] = float64(e.Stats.Pending)
		values[series{key, "group_delayed", "", ""}] = float64(e.Stats.Delayed)
		values[series{key, "group_dead_letters", "", ""}] = float64(e.Stats.DeadLetters)
		values[series{key, "stats_last_success_timestamp_seconds", "", ""}] = float64(time.Now().Unix())
	}
}

var escape = strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\"", "\\\"")

func (s series) label() string {
	key := "wego_messaging_" + s.name + "{service=\"" + escape.Replace(s.service) + "\",topic=\"" + escape.Replace(s.topic) + "\",group=\"" + escape.Replace(s.group) + "\""
	if s.operation != "" {
		key += ",operation=\"" + s.operation + "\""
	}
	if s.result != "" {
		key += ",result=\"" + s.result + "\""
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

// Handler serves a Prometheus text snapshot without contacting the stream.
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
