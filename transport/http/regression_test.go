package http

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/gin-gonic/gin"
)

func TestBindingAndRoutes(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1"} {
		s := NewHTTPServer(WithHost(net.ParseIP(host)), WithPort(8082))
		if want := net.JoinHostPort(host, "8082"); s.Addr != want {
			t.Errorf("address %q, want %q", s.Addr, want)
		}
	}
	s := NewHTTPServer(WithAccessLog(true, 0, 0))
	s.SetAuthMiddleware(func(c *gin.Context) { c.Header("X-Auth", "ok"); c.Next() })
	for _, method := range []string{"GET", "PUT", "POST", "DELETE", "PATCH", "HEAD", "OPTIONS", "PROPFIND"} {
		s.RegisterRoute(method, "/items", func(c *gin.Context) { c.Status(204) })
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, httptest.NewRequest(method, "/items", nil))
		if w.Code != 204 || w.Header().Get("X-Auth") != "ok" {
			t.Errorf("%s: %d %v", method, w.Code, w.Header())
		}
	}
}

func TestPanicMetrics(t *testing.T) {
	metrics := telemetry.NewRegistry()
	s := NewHTTPServer(WithTelemetry(nil, metrics))
	s.RegisterRoute("GET", "/items/:id", func(c *gin.Context) { panic("internal detail") })
	w := httptest.NewRecorder()
	s.Handler.ServeHTTP(w, httptest.NewRequest("GET", "/items/42", nil))
	if w.Code != 500 || w.Header().Get("X-Request-ID") == "" || strings.Contains(w.Body.String(), "internal detail") {
		t.Fatalf("response %v", w)
	}
	scrape := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(scrape, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(scrape.Body.String(), `wego_http_server_requests_total{method="GET",route="/items/:id",status="500"} 1`) {
		t.Fatalf("metrics: %s", scrape.Body.String())
	}
}

func TestSingleHTTPStart(t *testing.T) {
	s := NewHTTPServer(WithHost(net.IPv4(127, 0, 0, 1)))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err == nil {
		t.Error("second Start succeeded")
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err == nil {
		t.Error("restarted after Stop")
	}
	_ = s.Close()
}
