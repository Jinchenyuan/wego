package middleware

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type CORSConfig struct {
	AllowedOrigins []string
	AllowedMethods []string
	AllowedHeaders []string
	MaxAge         time.Duration
}

func SecurityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		c.Next()
	}
}

func CORS(cfg CORSConfig) gin.HandlerFunc {
	origins := make(map[string]struct{}, len(cfg.AllowedOrigins))
	for _, origin := range cfg.AllowedOrigins {
		origins[strings.TrimSpace(origin)] = struct{}{}
	}
	methods := slices.Clone(cfg.AllowedMethods)
	if len(methods) == 0 {
		methods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
	}
	for i, m := range methods {
		methods[i] = strings.TrimSpace(m)
	}
	headers := slices.Clone(cfg.AllowedHeaders)
	if len(headers) == 0 {
		headers = []string{"Authorization", "Content-Type", "X-Request-ID"}
	}
	for i, h := range headers {
		headers[i] = http.CanonicalHeaderKey(strings.TrimSpace(h))
	}
	allowedMethods, allowedHeaders := strings.Join(methods, ", "), strings.Join(headers, ", ")
	return func(c *gin.Context) {
		vary(c.Writer.Header(), "Origin")
		origin := c.GetHeader("Origin")
		_, allowed := origins[origin]
		method := c.GetHeader("Access-Control-Request-Method")
		if c.Request.Method == http.MethodOptions {
			vary(c.Writer.Header(), "Access-Control-Request-Method")
			vary(c.Writer.Header(), "Access-Control-Request-Headers")
		}
		if c.Request.Method == http.MethodOptions && origin != "" && method != "" {
			if !allowed || !slices.Contains(methods, method) || !allowsHeaders(c.Request.Header.Values("Access-Control-Request-Headers"), headers) {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "CORS preflight denied"})
				return
			}
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Methods", allowedMethods)
			c.Header("Access-Control-Allow-Headers", allowedHeaders)
			if cfg.MaxAge > 0 {
				c.Header("Access-Control-Max-Age", strconv.FormatInt(int64(cfg.MaxAge/time.Second), 10))
			}
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		if allowed && origin != "" && slices.Contains(methods, c.Request.Method) {
			c.Header("Access-Control-Allow-Origin", origin)
		}
		c.Next()
	}
}

func allowsHeaders(requested, allowed []string) bool {
	for _, line := range requested {
		for name := range strings.SplitSeq(line, ",") {
			if !slices.Contains(allowed, http.CanonicalHeaderKey(strings.TrimSpace(name))) {
				return false
			}
		}
	}
	return true
}

func vary(h http.Header, key string) {
	for _, line := range h.Values("Vary") {
		for field := range strings.SplitSeq(line, ",") {
			field = strings.TrimSpace(field)
			if field == "*" || strings.EqualFold(field, key) {
				return
			}
		}
	}
	h.Add("Vary", key)
}

// RateLimit applies a process-local token bucket. Distributed limits belong at
// the gateway. A nonpositive rate disables the limit. A nonpositive burst
// defaults to one second of tokens. Each positive burst is used as given.
func RateLimit(rate int, burst int) gin.HandlerFunc {
	if rate <= 0 {
		return func(c *gin.Context) { c.Next() }
	}
	if burst <= 0 {
		burst = rate
	}
	var mu sync.Mutex
	tokens, last := float64(burst), time.Now()
	return func(c *gin.Context) {
		mu.Lock()
		now := time.Now()
		tokens += now.Sub(last).Seconds() * float64(rate)
		if tokens > float64(burst) {
			tokens = float64(burst)
		}
		last = now
		allowed := tokens >= 1
		if allowed {
			tokens--
		}
		mu.Unlock()
		if !allowed {
			c.Header("Retry-After", "1")
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate limit exceeded"})
			return
		}
		c.Next()
	}
}

// MaxConcurrent shares one in-flight request budget across all routes using
// this handler. A nonpositive limit disables admission control.
func MaxConcurrent(limit int) gin.HandlerFunc {
	if limit <= 0 {
		return func(c *gin.Context) { c.Next() }
	}
	slots := make(chan struct{}, limit)
	return func(c *gin.Context) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
			c.Next()
		default:
			c.Header("Retry-After", "1")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "server busy"})
		}
	}
}
