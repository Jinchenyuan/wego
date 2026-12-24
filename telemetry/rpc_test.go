package telemetry

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestRPCMetrics(t *testing.T) {
	r := NewRegistry()
	scrape := func() string {
		w := httptest.NewRecorder()
		r.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		return w.Body.String()
	}
	finish := r.BeginRPC(true, "orders", "Get")
	if !strings.Contains(scrape(), `wego_rpc_server_in_flight{method="Get",service="orders"} 1`) {
		t.Fatal(scrape())
	}
	finish("ok")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				r.BeginRPC(true, "orders", "Get")("ok")
			}
		})
	}
	_ = scrape()
	wg.Wait()
	out := scrape()
	for _, want := range []string{
		`wego_rpc_server_in_flight{method="Get",service="orders"} 0`,
		`wego_rpc_server_request_duration_seconds_count{method="Get",service="orders",status="ok"} 401`,
		`wego_rpc_server_requests_total{method="Get",service="orders",status="ok"} 401`,
	} {
		if !strings.Contains(out, want) {
			t.Fatal(out)
		}
	}
	for i := range maxRPCRoutes + 100 {
		r.BeginRPC(false, "orders", strconv.Itoa(i))("ok")
	}
	if len(r.rpc) > maxRPCRoutes+1 || !strings.Contains(scrape(), `method="_other",service="_other"`) {
		t.Fatal("unbounded route labels")
	}
}
