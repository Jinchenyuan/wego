package telemetry

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestRoutingMetrics(t *testing.T) {
	r := NewRegistry()
	record := r.RecordRPCRouting
	scrape := func() string {
		w := httptest.NewRecorder()
		r.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		return w.Body.String()
	}
	record("orders", "get", "isolated", "transport", "heartbeat", "")
	record("orders", "get", "probe", "method", "", "failure")
	record("orders", "get", "probe", "method", "", "neutral")
	record("orders", "get", "recovered", "method", "", "")
	record("orders", "get", "isolated", "method", "secret", "")
	record("orders", "get", "probe", "method", "", "secret")
	record("orders", "get", "selected", "", "", "")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				record("orders", "get", "no_eligible", "", "", "")
			}
		})
	}
	_ = scrape()
	wg.Wait()
	got := scrape()
	for _, want := range []string{
		`wego_rpc_client_isolations_total{method="",reason="heartbeat",scope="transport",service="orders"} 1`,
		`wego_rpc_client_probes_total{method="get",result="failure",scope="method",service="orders"} 1`,
		`wego_rpc_client_probes_total{method="get",result="neutral",scope="method",service="orders"} 1`,
		`wego_rpc_client_recoveries_total{method="get",scope="method",service="orders"} 1`,
		`wego_rpc_client_no_eligible_total{method="get",service="orders"} 200`,
	} {
		if !strings.Contains(got, want) {
			t.Fatal(got)
		}
	}
	if strings.Contains(got, "secret") || strings.Count(got, "\n") != 5 {
		t.Fatal(got)
	}
	record("orders", strings.Repeat("x", 129), "no_eligible", "", "", "")
	for i := range maxRPCRoutes + 5 {
		record("orders", strconv.Itoa(i), "no_eligible", "", "", "")
	}
	record("orders", "get", "no_eligible", "", "", "")
	got = scrape()
	if len(r.routing) > maxRPCRoutes+1 || !strings.Contains(got, `method="_other",service="_other"`) ||
		!strings.Contains(got, `method="get",service="orders"} 201`) || strings.Contains(got, strings.Repeat("x", 129)) {
		t.Fatal("unbounded or lost route")
	}
}
