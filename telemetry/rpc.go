package telemetry

import "time"

// Bound both the number of routes and the size of retained label values.
// Even a client using dynamic method names cannot grow the registry forever.
const maxRPCRoutes = 1024

type rpcRoute struct {
	server          bool
	service, method string
}

type rpcSeries struct {
	inFlight int64
	outcomes map[string]rpcTotals
}

type rpcTotals struct {
	calls   uint64
	seconds float64
}

// BeginRPC starts an in-flight measurement. The caller invokes the returned
// closure exactly once with the bounded status from the RPC runtime.
func (r *Registry) BeginRPC(server bool, service, method string) func(string) {
	if r == nil {
		return nil
	}
	key := rpcRoute{server, service, method}
	r.mu.Lock()
	if r.rpc == nil {
		r.rpc = make(map[rpcRoute]*rpcSeries)
	}
	series := r.rpc[key]
	if series == nil {
		if len(r.rpc) >= maxRPCRoutes || len(service) > 128 || len(method) > 128 {
			key = rpcRoute{server, "_other", "_other"}
			series = r.rpc[key]
		}
		if series == nil {
			series = &rpcSeries{outcomes: make(map[string]rpcTotals)}
			r.rpc[key] = series
		}
	}
	series.inFlight++
	r.mu.Unlock()
	start := time.Now()
	return func(status string) {
		elapsed := time.Since(start).Seconds()
		r.mu.Lock()
		series.inFlight--
		if _, ok := series.outcomes[status]; !ok && (len(series.outcomes) >= 24 || len(status) > 48) {
			status = "other"
		}
		v := series.outcomes[status]
		v.calls++
		v.seconds += elapsed
		series.outcomes[status] = v
		r.mu.Unlock()
	}
}

func addRPCMetrics(snapshot map[string]float64, routes map[rpcRoute]rpcSeries) {
	for key, series := range routes {
		prefix := "wego_rpc_client_"
		if key.server {
			prefix = "wego_rpc_server_"
		}
		labels := `{method="` + escapeLabelValue(key.method) + `",service="` + escapeLabelValue(key.service) + `"`
		snapshot[prefix+"in_flight"+labels+"}"] += float64(series.inFlight)
		for status, v := range series.outcomes {
			suffix := labels + `,status="` + escapeLabelValue(status) + `"}`
			snapshot[prefix+"requests_total"+suffix] += float64(v.calls)
			snapshot[prefix+"request_duration_seconds_count"+suffix] += float64(v.calls)
			snapshot[prefix+"request_duration_seconds_sum"+suffix] += v.seconds
		}
	}
}
