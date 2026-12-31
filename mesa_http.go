package wego

import (
	"net"
	"net/http"

	"github.com/Jinchenyuan/wego/middleware"
	"github.com/Jinchenyuan/wego/transport"
	httptransport "github.com/Jinchenyuan/wego/transport/http"
	"github.com/gin-gonic/gin"
)

func (m *Mesa) configureHTTP() {
	cfg := m.opts.HTTPConfig
	if cfg.Port == 0 {
		return
	}
	m.httpServer = httptransport.NewHTTPServer(
		httptransport.WithHost(net.ParseIP(cfg.Host)),
		httptransport.WithPort(cfg.Port),
		httptransport.WithType(transport.HTTP),
		httptransport.WithTimeouts(cfg.ReadHeaderTimeout, cfg.ReadTimeout, cfg.WriteTimeout, cfg.IdleTimeout),
		httptransport.WithMaxHeaderBytes(cfg.MaxHeaderBytes),
		httptransport.WithMaxBodyBytes(cfg.MaxBodyBytes),
		httptransport.WithRequestTimeout(cfg.RequestTimeout),
		httptransport.WithAccessLog(cfg.DisableAccessLog, cfg.AccessLogSampleRate, cfg.SlowRequestThreshold),
		httptransport.WithTelemetry(m.Telemetry, m.Metrics),
	)
	m.httpServer.GetEngine().Use(m.trackHTTPHandler)
	m.registerHealthRoutes(m.httpServer)
	// Gin snapshots middleware on registration. Keep probes outside the budget.
	if cfg.MaxConcurrentRequests > 0 {
		m.httpServer.GetEngine().Use(middleware.MaxConcurrent(cfg.MaxConcurrentRequests))
	}
	m.servers = append(m.servers, m.httpServer)
}

// Closing a connection cancels the request but does not join its handler.
// Admit requests under the same lock that publishes StateStopping so no
// new handler can start using shared resources after the final Wait.
func (m *Mesa) trackHTTPHandler(c *gin.Context) {
	m.runtimeMu.RLock()
	state := m.state
	if state == StateStopping || state == StateStopped {
		m.runtimeMu.RUnlock()
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, HealthStatus{State: state})
		return
	}
	m.httpHandlers.Add(1)
	m.runtimeMu.RUnlock()
	defer m.httpHandlers.Done()
	c.Next()
}

func (m *Mesa) registerHealthRoutes(server *httptransport.Server) {
	server.GetEngine().GET("/livez", func(c *gin.Context) {
		status := m.Liveness()
		code := 200
		if !status.OK {
			code = 503
		}
		c.JSON(code, status)
	})
	server.GetEngine().GET("/readyz", func(c *gin.Context) {
		status := m.Readiness(c.Request.Context())
		code := 200
		if !status.OK {
			code = 503
		}
		c.JSON(code, status)
	})
	server.GetEngine().GET("/metrics", gin.WrapH(m.Metrics.Handler()))
}
