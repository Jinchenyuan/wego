package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
)

func request(h http.Handler, method, path string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestCORS(t *testing.T) {
	const origin = "https://app.example"
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Header("Vary", "Accept-Encoding, origin"); c.Next() }, CORS(CORSConfig{
		AllowedOrigins: []string{origin}, MaxAge: 10 * time.Minute,
	}), SecurityHeaders())
	r.OPTIONS("/", func(c *gin.Context) { c.Status(202) })
	r.GET("/", func(c *gin.Context) { c.Status(200) })
	for _, tc := range []struct {
		origin, method, headers string
		code                    int
	}{
		{origin, "PATCH", "authorization, x-request-id", 204},
		{origin, "PATCH", "X-Other", 403},
		{origin, "TRACE", "Content-Type", 403},
		{"https://other.example", "GET", "Authorization", 403},
	} {
		w := request(r, "OPTIONS", "/", "Origin", tc.origin, "Access-Control-Request-Method", tc.method, "Access-Control-Request-Headers", tc.headers)
		h := w.Header()
		if w.Code != tc.code {
			t.Fatal(tc, w.Code)
		}
		if w.Code == 204 {
			if h.Get("Access-Control-Allow-Origin") != origin || h.Get("Access-Control-Max-Age") != "600" || !strings.Contains(h.Get("Access-Control-Allow-Methods"), "PATCH") || !strings.Contains(h.Get("Access-Control-Allow-Headers"), "Authorization") {
				t.Fatal(h)
			}
		} else if h.Get("Access-Control-Allow-Origin") != "" {
			t.Fatal(h)
		}
		if got := strings.Join(h.Values("Vary"), ", "); got != "Accept-Encoding, origin, Access-Control-Request-Method, Access-Control-Request-Headers" {
			t.Fatal(got)
		}
	}
	if w := request(r, "OPTIONS", "/", "Origin", origin); w.Code != 202 {
		t.Fatal(w)
	}
	w := request(r, "GET", "/", "Origin", origin)
	if w.Header().Get("Access-Control-Allow-Origin") != origin || w.Code != 200 {
		t.Fatal(w)
	}
	for _, key := range []string{"X-Content-Type-Options", "X-Frame-Options", "Content-Security-Policy", "Referrer-Policy"} {
		if w.Header().Get(key) == "" {
			t.Fatal(key)
		}
	}
	if request(r, "GET", "/", "Origin", "https://other.example").Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("unexpected CORS grant")
	}
}

func TestRateLimitBurstAndRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := gin.New()
		r.GET("/", RateLimit(10, 2), func(c *gin.Context) { c.Status(204) })
		for _, want := range []int{204, 204, 429} {
			w := request(r, "GET", "/")
			if w.Code != want || want == 429 && w.Header().Get("Retry-After") != "1" {
				t.Fatal(w)
			}
		}
		time.Sleep(100 * time.Millisecond)
		if w := request(r, "GET", "/"); w.Code != 204 {
			t.Fatal(w)
		}
		if w := request(r, "GET", "/"); w.Code != 429 {
			t.Fatal(w)
		}
	})
}

func TestConcurrentRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := gin.New()
		r.GET("/", RateLimit(7, 0), func(c *gin.Context) { calls.Add(1) })
		var wg sync.WaitGroup
		for range 64 {
			wg.Go(func() { request(r, "GET", "/") })
		}
		wg.Wait()
		if calls.Load() != 7 {
			t.Fatal(calls.Load())
		}
	})
}

func TestMaxConcurrentRelease(t *testing.T) {
	r := gin.New()
	r.Use(gin.RecoveryWithWriter(nil), RateLimit(0, 0), MaxConcurrent(0), MaxConcurrent(1))
	entered, release := make(chan struct{}), make(chan struct{})
	r.GET("/hold", func(c *gin.Context) { close(entered); <-release; c.Status(204) })
	r.GET("/panic", func(*gin.Context) { panic("test") })
	r.GET("/", func(c *gin.Context) { c.Status(204) })
	done := make(chan int, 1)
	go func() { done <- request(r, "GET", "/hold").Code }()
	<-entered
	w := request(r, "GET", "/")
	close(release)
	if w.Code != 503 || w.Header().Get("Retry-After") != "1" || <-done != 204 {
		t.Fatal(w)
	}
	if request(r, "GET", "/panic").Code != 500 || request(r, "GET", "/").Code != 204 {
		t.Fatal("leaked slot")
	}
}
