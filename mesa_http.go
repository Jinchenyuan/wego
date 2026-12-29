package wego

import (
	"net"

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
		httptransport.WithHost(net.ParseIP("0.0.0.0")),
		httptransport.WithPort(cfg.Port),
		httptransport.WithType(transport.HTTP),
		httptransport.WithTimeouts(cfg.ReadHeaderTimeout, cfg.ReadTimeout, cfg.WriteTimeout, cfg.IdleTimeout),
		httptransport.WithMaxHeaderBytes(cfg.MaxHeaderBytes),
		httptransport.WithMaxBodyBytes(cfg.MaxBodyBytes),
		httptransport.WithRequestTimeout(cfg.RequestTimeout),
		httptransport.WithAccessLog(cfg.DisableAccessLog, cfg.AccessLogSampleRate, cfg.SlowRequestThreshold),
		httptransport.WithTelemetry(m.Telemetry, m.Metrics),
	)
	m.registerHealthRoutes(m.httpServer)
	m.servers = append(m.servers, m.httpServer)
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
