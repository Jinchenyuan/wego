package scheduler_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	mesa "github.com/Jinchenyuan/wego/integration/scheduler"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
	"github.com/Jinchenyuan/wego/transport"
	httptransport "github.com/Jinchenyuan/wego/transport/http"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/baggage"
)

type countedStore struct {
	*memory.Store
	calls atomic.Int32
}

func (s *countedStore) StoreStats(ctx context.Context, ns string) (scheduler.StoreStats, error) {
	s.calls.Add(1)
	return s.Store.StoreStats(ctx, ns)
}

type observer func(scheduler.Event)

func (f observer) Observe(e scheduler.Event) { f(e) }

func metrics(m *wego.Mesa) string {
	w := httptest.NewRecorder()
	m.Metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	return w.Body.String()
}

func TestObservationValidation(t *testing.T) {
	for _, cfg := range []mesa.Config{
		{Backend: mesa.Memory(), Baggage: true},
		{Backend: mesa.Memory(), Options: []scheduler.Option{scheduler.WithStoreStats(time.Minute)}},
	} {
		opt := mesa.WithConfig(cfg)
		check(t, wego.ValidateOptions(opt), scheduler.ErrInvalidOption)
		_, err := wego.New(opt)
		check(t, err, scheduler.ErrInvalidOption)
	}
}

func TestObservation(t *testing.T) {
	store, err := memory.New()
	check(t, err, nil)
	counted := &countedStore{Store: store}
	t.Cleanup(func() { store.Close(context.Background()) })
	var scheduled atomic.Int32
	var executed atomic.Int32
	handled := make(chan struct{})
	custom := observer(func(e scheduler.Event) {
		switch e.Kind {
		case scheduler.EventSchedule:
			scheduled.Add(1)
		case scheduler.EventExecutionEnd:
			executed.Add(1)
		}
	})
	middleware := func(ctx context.Context, info scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
		if info.Headers["baggage"] != "tenant=one" || baggage.FromContext(ctx).Member("tenant").Value() != "one" {
			t.Error("tracing should run before custom middleware", info.Operation)
		}
		return ctx, nil, nil
	}
	m, err := wego.New(
		mesa.WithConfig(mesa.Config{Name: "producer", Backend: mesa.FromStore(counted), ProducerOnly: true, Metrics: true, Tracing: true, Baggage: true,
			Options: []scheduler.Option{scheduler.WithStoreStats(time.Hour), scheduler.WithObserver(custom), scheduler.WithScheduleMiddleware(middleware)}}),
		mesa.WithConfig(mesa.Config{Name: "worker", Backend: mesa.FromStore(counted), Metrics: true, Tracing: true, Baggage: true,
			Options: []scheduler.Option{scheduler.WithObserver(custom), scheduler.WithExecuteMiddleware(middleware)},
			Handlers: map[string]scheduler.Handler{"expire": scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
				if baggage.FromContext(ctx).Member("tenant").Value() != "one" {
					t.Error("lost baggage")
				}
				close(handled)
				return nil
			})}}),
		mesa.WithConfig(mesa.Config{Name: "silent", Backend: mesa.Memory(), ProducerOnly: true}))
	check(t, err, nil)
	bg, err := baggage.Parse("tenant=one")
	check(t, err, nil)
	ctx := baggage.ContextWithBaggage(t.Context(), bg)
	for _, name := range []string{"producer", "silent"} {
		_, err = mesa.MustGet(m, name).Schedule(ctx, job("private-key"))
		check(t, err, nil)
	}
	if counted.calls.Load() != 0 {
		t.Fatal("snapshot before Start")
	}
	run := start(t, m)
	await(t, handled)
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(metrics(m), "wego_scheduler_store_pending") {
		if time.Now().After(deadline) {
			t.Fatal("no snapshot")
		}
		time.Sleep(time.Millisecond)
	}
	check(t, m.Shutdown(t.Context()), nil)
	check(t, <-run, nil)
	for range 3 {
		body := metrics(m)
		for _, want := range []string{
			`wego_scheduler_scheduled_total{service="producer",namespace="default",task_type="expire",result="ok"} 1`,
			`wego_scheduler_executions_total{service="worker",namespace="default",task_type="expire",result="ok"} 1`,
			`wego_scheduler_store_pending{service="producer"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %s", want)
			}
		}
		for _, unwanted := range []string{"private-key", `wego_scheduler_scheduled_total{service="silent"`, `wego_scheduler_store_pending{service="worker"`} {
			if strings.Contains(body, unwanted) {
				t.Error(unwanted)
			}
		}
	}
	if counted.calls.Load() != 1 || scheduled.Load() != 1 || executed.Load() != 1 {
		t.Fatal(counted.calls.Load(), scheduled.Load(), executed.Load())
	}
}

func TestFaultIsolation(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	check(t, err, nil)
	addr, port := ln.Addr().String(), ln.Addr().(*net.TCPAddr).Port
	check(t, ln.Close(), nil)
	store, err := memory.New()
	check(t, err, nil)
	m, err := wego.New(wego.WithHttpPort(port), wego.WithWegoRPCRegistry(&discovery.Memory{}),
		mesa.WithConfig(mesa.Config{Name: "broken", Backend: mesa.FromStore(store), Options: []scheduler.Option{
			scheduler.WithPollInterval(5 * time.Millisecond), scheduler.WithErrorHandler(func(scheduler.RuntimeError) {})}}),
		mesa.WithConfig(mesa.Config{Backend: mesa.Memory(), Metrics: true}))
	check(t, err, nil)
	srv := m.GetServerByType(transport.HTTP).(*httptransport.Server)
	srv.Addr = addr
	srv.GetEngine().GET("/business", func(c *gin.Context) { c.String(200, "ok") })
	check(t, m.RegisterRPC("orders", rpc.NewMethod("echo", codec.JSON, func(_ context.Context, v *int) (*int, error) { return v, nil })), nil)
	bad, good := mesa.MustGet(m, "broken"), mesa.MustGet(m)
	handled := make(chan struct{})
	bad.MustHandle("expire", scheduler.HandlerFunc(noop))
	good.MustHandle("expire", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { close(handled); return nil }))
	run := start(t, m)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if !m.Readiness(ctx).OK {
		t.Fatal("not initially ready")
	}
	check(t, store.Close(ctx), nil)
	check(t, bad.Wait(ctx), scheduler.ErrStoreClosed)
	status := m.Readiness(ctx)
	if status.OK || status.State != wego.StateRunning || !status.Checks["component.scheduler"].OK || status.Checks["component.broken"].Error != scheduler.ErrRuntimeFailed.Error() {
		t.Fatal(status)
	}
	_, err = good.Schedule(ctx, job("healthy"))
	check(t, err, nil)
	await(t, handled)
	for path, want := range map[string]int{"/livez": 200, "/readyz": 503, "/business": 200, "/metrics": 200} {
		req, err := http.NewRequestWithContext(ctx, "GET", "http://"+addr+path, nil)
		check(t, err, nil)
		resp, err := http.DefaultClient.Do(req)
		check(t, err, nil)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		check(t, err, nil)
		if resp.StatusCode != want || strings.Contains(string(body), scheduler.ErrStoreClosed.Error()) || (path == "/metrics" && !strings.Contains(string(body), "wego_scheduler_scheduled_total")) {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
	client, err := m.RPCClient()
	check(t, err, nil)
	var response int
	check(t, client.Call(ctx, "orders", "echo", 42, &response), nil)
	if response != 42 {
		t.Fatal(response)
	}
	check(t, m.Shutdown(ctx), scheduler.ErrStoreClosed)
	check(t, <-run, scheduler.ErrStoreClosed)
}
