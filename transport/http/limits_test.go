package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/middleware"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/Jinchenyuan/wego/transport"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestBodyLimits(t *testing.T) {
	s := NewHTTPServer(WithMaxBodyBytes(4), WithMaxHeaderBytes(1024), WithType(transport.HTTP))
	if s.MaxHeaderBytes != 1024 || s.GetType() != transport.HTTP {
		t.Fatal("missing options")
	}
	calls := 0
	s.RegisterRoute("POST", "/upload", func(c *gin.Context) {
		calls++
		data, err := io.ReadAll(c.Request.Body)
		if err == nil {
			c.String(200, string(data))
		}
	})
	for _, tc := range []struct {
		body              string
		chunked           bool
		status, wantCalls int
	}{
		{"12345", false, 413, 0}, {"12345", true, 413, 1}, {"1234", true, 200, 2}, {"1234", false, 200, 3},
	} {
		req := httptest.NewRequest("POST", "/upload", strings.NewReader(tc.body))
		if tc.chunked {
			req.ContentLength = -1
		}
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, req)
		if calls != tc.wantCalls || w.Code != tc.status || w.Code == 413 && !strings.Contains(w.Body.String(), "too large") {
			t.Fatalf("%+v calls=%d status=%d body=%s", tc, calls, w.Code, w.Body)
		}
	}
}

func TestRequestDeadlineAndStreaming(t *testing.T) {
	s := NewHTTPServer(WithRequestTimeout(10*time.Millisecond), WithAccessLog(false, 1, time.Second))
	s.RegisterRoute("GET", "/wait", func(c *gin.Context) { <-c.Request.Context().Done() })
	s.RegisterRoute("GET", "/stream", func(c *gin.Context) {
		c.String(202, "partial")
		c.Writer.Flush()
		<-c.Request.Context().Done()
	})
	s.RegisterRoute("GET", "/panic", func(c *gin.Context) { c.String(201, "written"); panic("after write") })
	for _, tc := range []struct {
		path string
		code int
		body string
	}{
		{"/wait", 504, `{"error":"request timeout"}`}, {"/stream", 202, "partial"}, {"/panic", 201, "written"},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.Header.Set("X-Request-ID", "client-id")
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, req)
		if w.Code != tc.code || w.Body.String() != tc.body || w.Header().Get("X-Request-ID") != "client-id" {
			t.Fatalf("%s: %d %v", tc.path, w.Code, w.Body)
		}
	}
}

func TestRecoveryObservability(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer otel.SetTracerProvider(previous)
	defer tp.Shutdown(context.Background())
	log := logger.GetLogger("http")
	old := log.Output()
	defer log.SetOutput(old)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	runtime, err := telemetry.New(t.Context(), telemetry.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Shutdown(t.Context())
	s := NewHTTPServer(WithTelemetry(runtime, nil), WithMaxConcurrentRequests(1))
	s.RegisterRoute("GET", "/panic/:id", func(c *gin.Context) { panic("private") })
	s.RegisterRoute("GET", "/ok", func(c *gin.Context) { c.Status(204) })
	for _, path := range []string{"/panic/101", "/ok", "/missing"} {
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	}
	spans := recorder.Ended()
	if len(spans) != 3 || spans[0].Name() != "GET /panic/:id" || spans[0].Status().Code != codes.Error || spans[1].Status().Code == codes.Error || spans[2].Name() != "GET unmatched" {
		t.Fatalf("spans %v", spans)
	}
	if strings.Contains(buf.String(), "private") || strings.Contains(buf.String(), "/panic/101") {
		t.Error("HTTP log contained panic data or raw request path")
	}
	if !strings.Contains(buf.String(), "route=/panic/:id status=500") {
		t.Fatalf("access log %s", buf.String())
	}
}

func TestHTTPStartValidationAndRetry(t *testing.T) {
	if NewHTTPServer(WithMaxConcurrentRequests(-1)).Start(t.Context()) == nil {
		t.Fatal("negative limit")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := NewHTTPServer(WithHost(net.ParseIP("127.0.0.1")), WithPort(ln.Addr().(*net.TCPAddr).Port))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(s.Start(ctx), context.Canceled) {
		t.Fatal("canceled Start")
	}
	if err := s.Start(t.Context()); err == nil {
		t.Fatal("occupied listener")
	}
	ln.Close()
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRejectionMetrics(t *testing.T) {
	metrics := telemetry.NewRegistry()
	s := NewHTTPServer(WithTelemetry(nil, metrics), WithAccessLog(true, 0, 0), WithMaxBodyBytes(2), WithRequestTimeout(10*time.Millisecond))
	api := s.GetEngine().Group("/api")
	ok := func(c *gin.Context) { c.Status(204) }
	api.POST("/auth", middleware.Authenticate(nil), ok)
	api.POST("/rate", middleware.RateLimit(1, 1), ok)
	api.POST("/size", ok)
	api.POST("/timeout", func(c *gin.Context) { <-c.Request.Context().Done() })
	for _, tc := range []struct {
		path, body string
		code       int
	}{
		{"auth", "", 401}, {"rate", "", 204}, {"rate", "", 429}, {"size", "abc", 413}, {"timeout", "", 504},
	} {
		w := httptest.NewRecorder()
		path := "/api/" + tc.path
		s.Handler.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(tc.body)))
		if w.Code != tc.code || w.Header().Get("X-Request-ID") == "" {
			t.Fatalf("%s: %d", path, w.Code)
		}
		scrape := httptest.NewRecorder()
		metrics.Handler().ServeHTTP(scrape, httptest.NewRequest("GET", "/metrics", nil))
		want := fmt.Sprintf(`wego_http_server_requests_total{method="POST",route="%s",status="%d"} 1`, path, w.Code)
		if !strings.Contains(scrape.Body.String(), want) {
			t.Fatal(want, scrape.Body)
		}
	}
}

func TestForwardedAddressRequiresTrustedProxy(t *testing.T) {
	s := NewHTTPServer(WithAccessLog(true, 0, 0))
	s.RegisterRoute("GET", "/", func(c *gin.Context) { c.String(200, c.ClientIP()) })
	for _, want := range []string{"192.0.2.1", "192.0.2.2"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "192.0.2.1:54321"
		req.Header.Set("X-Forwarded-For", "192.0.2.2")
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, req)
		if w.Body.String() != want {
			t.Errorf("got client %s, want %s", w.Body.String(), want)
		}
		if err := s.GetEngine().SetTrustedProxies([]string{"192.0.2.1"}); err != nil {
			t.Fatal(err)
		}
	}
}
