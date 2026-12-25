package telemetry

import "strings"

type routingKey struct {
	metric, scope, reason, result string
}

// RecordRPCRouting counts only known events and bounded labels. Routing
// counters have their own budget so they cannot evict request metrics.
func (r *Registry) RecordRPCRouting(service, method, kind, scope, reason, result string) {
	if r == nil {
		return
	}
	var key routingKey
	if kind != "no_eligible" {
		switch scope {
		case "transport":
			key.scope, method = "transport", ""
		case "method":
			key.scope = "method"
		default:
			return
		}
	}
	switch kind {
	case "isolated":
		switch reason {
		case "timeout", "transport_error", "disconnect", "heartbeat":
			key.metric, key.reason = "isolations", reason
		default:
			return
		}
	case "probe":
		switch result {
		case "success", "failure", "neutral":
			key.metric, key.result = "probes", result
		default:
			return
		}
	case "recovered":
		key.metric = "recoveries"
	case "no_eligible":
		key.metric = "no_eligible"
	default:
		return
	}

	route := rpcRoute{service: service, method: method}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.routing == nil {
		r.routing = make(map[rpcRoute]map[routingKey]uint64)
	}
	counts := r.routing[route]
	if counts == nil {
		if len(r.routing) >= maxRPCRoutes || len(service) > 128 || len(method) > 128 {
			route = rpcRoute{service: "_other", method: "_other"}
			counts = r.routing[route]
		}
		if counts == nil {
			route.service, route.method = strings.Clone(route.service), strings.Clone(route.method)
			counts = make(map[routingKey]uint64)
			r.routing[route] = counts
		}
	}
	counts[key]++
}

func addRoutingMetrics(snapshot map[string]float64, routes map[rpcRoute]map[routingKey]uint64) {
	for route, counts := range routes {
		for k, count := range counts {
			labels := map[string]string{"service": route.service, "method": route.method}
			if k.scope != "" {
				labels["scope"] = k.scope
			}
			if k.reason != "" {
				labels["reason"] = k.reason
			}
			if k.result != "" {
				labels["result"] = k.result
			}
			snapshot[metricKey("wego_rpc_client_"+k.metric+"_total", labels)] += float64(count)
		}
	}
}
