package http

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/gin-gonic/gin"
)

func TestProductionDefaultsAndRequestID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := NewHTTPServer()
	if s.ReadHeaderTimeout == 0 || s.ReadTimeout == 0 || s.WriteTimeout == 0 || s.IdleTimeout == 0 || s.MaxHeaderBytes == 0 {
		t.Fatal("unsafe HTTP defaults")
	}
	s.GetEngine().GET("/test", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	w := httptest.NewRecorder()
	s.Handler.ServeHTTP(w, httptest.NewRequest("GET", "/test", nil))
	if w.Header().Get("X-Request-ID") == "" {
		t.Fatal("missing request id")
	}
}

func BenchmarkHTTPRequestMiddleware(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	runtime, err := telemetry.New(context.TODO(), telemetry.Config{})
	if err != nil {
		b.Fatal(err)
	}
	defer runtime.Shutdown(b.Context())

	// Exercise complete access log writes while keeping benchmark output quiet.
	httpLogger := logger.GetLogger("http")
	previousLevel := httpLogger.Level()
	previousOutput := httpLogger.Output()
	httpLogger.SetLevel(logger.Info)
	httpLogger.SetOutput(io.Discard)
	b.Cleanup(func() {
		httpLogger.SetLevel(previousLevel)
		httpLogger.SetOutput(previousOutput)
	})

	for _, tc := range []struct {
		name             string
		disableAccessLog bool
		disableMetrics   bool
	}{
		{name: "metrics_and_access_log_disabled", disableAccessLog: true, disableMetrics: true},
		{name: "metrics_enabled_access_log_disabled", disableAccessLog: true},
		{name: "metrics_and_access_log_enabled", disableAccessLog: false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var metrics *telemetry.Registry
			if !tc.disableMetrics {
				metrics = telemetry.NewRegistry()
			}
			server := NewHTTPServer(
				WithTelemetry(runtime, metrics),
				WithAccessLog(tc.disableAccessLog, 1, time.Second),
			)
			server.GetEngine().GET("/benchmark/:id", func(c *gin.Context) { c.Status(http.StatusNoContent) })
			request := httptest.NewRequest(http.MethodGet, "/benchmark/42", nil)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				response := httptest.NewRecorder()
				server.Handler.ServeHTTP(response, request)
			}
		})
	}
}

func BenchmarkHTTPMetricRecording(b *testing.B) {
	for _, tc := range []struct {
		name   string
		record func(*telemetry.Registry)
	}{
		{
			name: "specialized_http_series",
			record: func(registry *telemetry.Registry) {
				registry.ObserveHTTPRequest(http.MethodGet, "/users/:id", "204", 0.001)
			},
		},
		{
			name: "generic_label_maps",
			record: func(registry *telemetry.Registry) {
				labels := map[string]string{"method": http.MethodGet, "route": "/users/:id", "status": "204"}
				registry.Inc("wego_http_server_requests_total", labels)
				registry.Observe("wego_http_server_request_duration_seconds", labels, 0.001)
			},
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			registry := telemetry.NewRegistry()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				tc.record(registry)
			}
		})
	}
}

func TestTimeoutOverrides(t *testing.T) {
	s := NewHTTPServer(WithTimeouts(time.Second, 2*time.Second, 3*time.Second, 4*time.Second))
	if s.ReadHeaderTimeout != time.Second || s.IdleTimeout != 4*time.Second {
		t.Fatal("timeout overrides not applied")
	}
}

func TestRegisterRouteWithoutAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := NewHTTPServer()
	s.RegisterRoute(http.MethodGet, "/public", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	w := httptest.NewRecorder()
	s.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/public", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusNoContent)
	}
}

func TestTelemetryMiddlewareRecordsRequest(t *testing.T) {
	runtime, err := telemetry.New(context.TODO(), telemetry.Config{})
	if err != nil {
		t.Fatalf("telemetry.New: %v", err)
	}
	metrics := telemetry.NewRegistry()
	s := NewHTTPServer(WithTelemetry(runtime, metrics))
	s.GetEngine().GET("/users/:id", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	w := httptest.NewRecorder()
	s.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/users/42", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d", w.Code)
	}
	metricsResponse := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(metricsResponse.Body.String(), `route="/users/:id"`) {
		t.Fatalf("metrics = %q", metricsResponse.Body.String())
	}
}
