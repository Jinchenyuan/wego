package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/middleware"
	"github.com/Jinchenyuan/wego/transport"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

var ErrServerStarted = errors.New("http server already started")

type Server struct {
	*http.Server
	auth      gin.HandlerFunc
	opts      options
	mu        sync.Mutex
	listener  net.Listener
	served    chan struct{}
	stopWatch func() bool
	serveErr  error
}

type requestTiming struct {
	startedAt time.Time
	duration  time.Duration
	complete  bool
}

const requestTimingKey = "wego_request_timing"

func NewHTTPServer(opts ...Options) *Server {
	o := options{
		Type: transport.HTTP, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20,
		MaxBodyBytes: 10 << 20, RequestTimeout: 30 * time.Second, AccessLogSampleRate: 0.1,
		SlowRequestThreshold: time.Second,
	}
	for _, opt := range opts {
		opt(&o)
	}

	hs := &Server{
		opts: o,
	}

	r := gin.New()
	// Trust the direct peer unless the application designates its proxies.
	_ = r.SetTrustedProxies(nil)
	r.Use(requestID())
	if !o.DisableAccessLog {
		r.Use(accessLog(o.AccessLogSampleRate, o.SlowRequestThreshold))
	}
	// Observe the final response, including recovered panics and rejected requests.
	r.Use(telemetryMiddleware(o), recovery(), requestLimits(o.MaxBodyBytes, o.RequestTimeout))
	if o.MaxConcurrentRequests > 0 {
		r.Use(middleware.MaxConcurrent(o.MaxConcurrentRequests))
	}
	host := ""
	if len(o.Host) > 0 {
		host = o.Host.String()
	}
	srv := &http.Server{
		Addr:              net.JoinHostPort(host, strconv.Itoa(o.Port)),
		Handler:           r,
		ReadHeaderTimeout: o.ReadHeaderTimeout,
		ReadTimeout:       o.ReadTimeout,
		WriteTimeout:      o.WriteTimeout,
		IdleTimeout:       o.IdleTimeout,
		MaxHeaderBytes:    o.MaxHeaderBytes,
	}
	hs.Server = srv

	return hs
}

func telemetryMiddleware(opts options) gin.HandlerFunc {
	return func(c *gin.Context) {
		timing, ok := c.Get(requestTimingKey)
		if !ok {
			timing = &requestTiming{startedAt: time.Now()}
			c.Set(requestTimingKey, timing)
		}
		requestTime := timing.(*requestTiming)
		ctx := c.Request.Context()
		if opts.Telemetry != nil {
			ctx = opts.Telemetry.Propagator().Extract(ctx, propagation.HeaderCarrier(c.Request.Header))
		}
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		ctx, span := opts.Telemetry.Tracer("wego/transport/http").Start(ctx, c.Request.Method+" "+route,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String("http.request.method", c.Request.Method)),
		)
		defer span.End()
		c.Request = c.Request.WithContext(ctx)
		c.Next()

		status := c.Writer.Status()
		span.SetAttributes(attribute.String("http.route", route), attribute.Int("http.response.status_code", status))
		if status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(status))
		}
		requestTime.duration = time.Since(requestTime.startedAt)
		requestTime.complete = true
		opts.Metrics.ObserveHTTPRequest(c.Request.Method, route, strconv.Itoa(status), requestTime.duration.Seconds())
	}
}

func requestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-ID")
		if id == "" {
			id = fmt.Sprintf("req-%d", time.Now().UnixNano())
		}
		c.Header("X-Request-ID", id)
		c.Set("request_id", id)
		c.Request = c.Request.WithContext(logger.ContextWithRequestID(c.Request.Context(), id))
		c.Next()
	}
}

// limitedBody remembers a streaming overflow even if the handler discards
// the read error. It never pre-reads or buffers the request.
type limitedBody struct {
	io.ReadCloser
	overflow bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			b.overflow = true
		}
	}
	return n, err
}

func abort(c *gin.Context, status int, message string) {
	if c.Writer.Written() {
		c.Abort()
		return
	}
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}

func requestLimits(maxBody int64, timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		var body *limitedBody
		if maxBody > 0 {
			if c.Request.ContentLength > maxBody {
				abort(c, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			if c.Request.Body != nil && c.Request.Body != http.NoBody {
				body = &limitedBody{ReadCloser: http.MaxBytesReader(c.Writer, c.Request.Body, maxBody)}
				c.Request.Body = body
			}
		}
		ctx := c.Request.Context()
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
		}
		c.Next()
		if body != nil && body.overflow {
			abort(c, http.StatusRequestEntityTooLarge, "request body too large")
		} else if ctx.Err() == context.DeadlineExceeded {
			abort(c, http.StatusGatewayTimeout, "request timeout")
		}
	}
}

func recovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if recover() != nil {
				// Paths and panic values can contain private application data.
				logger.GetLogger("http").ErrorContext(c.Request.Context(), "panic method=", c.Request.Method, " route=", c.FullPath(), " stack=", string(debug.Stack()))
				abort(c, http.StatusInternalServerError, "internal server error")
			}
		}()
		c.Next()
	}
}

func accessLog(successSampleRate float64, slowRequestThreshold time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		timing := &requestTiming{startedAt: time.Now()}
		c.Set(requestTimingKey, timing)
		c.Next()
		duration := timing.duration
		if !timing.complete {
			duration = time.Since(timing.startedAt)
		}
		status := c.Writer.Status()
		if status < http.StatusBadRequest && duration < slowRequestThreshold && successSampleRate < 1 && rand.Float64() >= successSampleRate {
			return
		}
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		fields := []any{"http method=", c.Request.Method, " route=", route, " status=", status, " duration_ms=", duration.Milliseconds(), " request_id=", strings.TrimSpace(c.GetString("request_id"))}
		log := logger.GetLogger("http")
		switch {
		case status >= http.StatusInternalServerError:
			log.ErrorContext(c.Request.Context(), fields...)
		case status >= http.StatusBadRequest:
			log.WarnContext(c.Request.Context(), fields...)
		default:
			log.InfoContext(c.Request.Context(), fields...)
		}
	}
}

func (s *Server) SetAuthMiddleware(auth gin.HandlerFunc) {
	s.auth = auth
}

func (s *Server) RegisterRoute(method string, path string, handler gin.HandlerFunc) {
	r := s.Handler.(*gin.Engine)
	handlers := []gin.HandlerFunc{handler}
	if s.auth != nil {
		handlers = append([]gin.HandlerFunc{s.auth}, handlers...)
	}
	r.Handle(method, path, handlers...)
}

func (s *Server) GetEngine() *gin.Engine {
	return s.Handler.(*gin.Engine)
}

func (s *Server) GetType() transport.NetType {
	return s.opts.Type
}

// Start binds once. A failed bind can be retried before a successful start.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.served != nil {
		return ErrServerStarted
	}
	if s.opts.MaxConcurrentRequests < 0 {
		return errors.New("negative HTTP concurrency limit")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", s.Addr)
	if err != nil {
		return err
	}
	s.listener = listener
	s.served = make(chan struct{})
	s.stopWatch = context.AfterFunc(ctx, func() { _ = s.Stop(context.Background()) })
	go func() {
		defer close(s.served)
		if err := s.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErr = err
		}
	}()
	return nil
}

func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	if s.listener == nil {
		s.mu.Unlock()
		return nil
	}
	s.listener = nil
	s.stopWatch()
	s.mu.Unlock()
	err := s.Shutdown(ctx)
	// Serve also closes a listener when Shutdown won the startup race.
	<-s.served
	return errors.Join(err, s.serveErr)
}
