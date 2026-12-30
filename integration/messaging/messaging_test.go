package messaging_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	mesa "github.com/Jinchenyuan/wego/integration/messaging"
	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/transport"
	httptransport "github.com/Jinchenyuan/wego/transport/http"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/trace"
)

func check(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func start(t *testing.T, m *wego.Mesa) <-chan error {
	t.Helper()
	run := make(chan error, 1)
	go func() { run <- m.Run(t.Context()) }()
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	wait := time.After(5 * time.Second)
	for m.State() != wego.StateRunning {
		select {
		case err := <-run:
			t.Fatalf("Run exited: %v", err)
		case <-wait:
			t.Fatal("startup timeout")
		case <-time.After(time.Millisecond):
		}
	}
	return run
}

func await(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout")
	}
}

func publish(t *testing.T, svc *messaging.Service) {
	t.Helper()
	_, err := svc.Publish(t.Context(), "orders", messaging.Message{Type: "created"})
	check(t, err, nil)
}

func metrics(m *wego.Mesa) string {
	w := httptest.NewRecorder()
	m.Metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	return w.Body.String()
}

func TestValidation(t *testing.T) {
	var typedNil *memory.Stream
	sub := messaging.Subscription{Topic: "orders", Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error { return nil })}
	for _, tc := range []struct {
		cfg  mesa.Config
		want error
	}{
		{mesa.Config{}, messaging.ErrStreamRequired},
		{mesa.Config{Backend: mesa.FromStream(typedNil)}, messaging.ErrStreamRequired},
		{mesa.Config{Backend: mesa.Memory(memory.WithCapacity(0))}, messaging.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Options: []messaging.Option{nil}}, messaging.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Options: []messaging.Option{messaging.WithGroupStats(0)}}, messaging.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Options: []messaging.Option{messaging.WithHandlerTimeout(-1)}}, messaging.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Subscriptions: []messaging.Subscription{{Topic: "t"}}}, messaging.ErrHandlerRequired},
		{mesa.Config{Backend: mesa.Memory(), Subscriptions: []messaging.Subscription{sub, sub}}, messaging.ErrDuplicateSubscription},
		{mesa.Config{Backend: mesa.Memory(), Options: []messaging.Option{messaging.WithRetryPolicy(messaging.RetryPolicy{Backoff: []time.Duration{time.Second}})}}, messaging.ErrUnsupportedCapability},
	} {
		opt := mesa.WithConfig(tc.cfg)
		check(t, wego.ValidateOptions(opt), tc.want)
		_, err := wego.New(opt)
		check(t, err, tc.want)
		var configErr *wego.ConfigError
		if !errors.As(err, &configErr) {
			t.Fatal(err)
		}
		if configErr.Field != "components.messaging" && configErr.Field != "components.messaging.backend" {
			t.Errorf("unexpected configuration field %q", configErr.Field)
		}
	}
	opt := mesa.WithConfig(mesa.Config{Backend: mesa.Memory()})
	_, err := wego.New(opt, opt)
	check(t, err, wego.ErrComponentExists)
	if err := wego.ValidateOptions(wego.WithResource(wego.ResourceFactory{Name: "component.messaging"})); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatal(err)
	}
}

func TestOwnership(t *testing.T) {
	borrowed, err := memory.New()
	check(t, err, nil)
	defer borrowed.Close(t.Context())
	owned := mesa.WithConfig(mesa.Config{Backend: mesa.Memory(), Options: []messaging.Option{messaging.WithStream(borrowed)}})
	for _, run := range []bool{false, true} {
		m, err := wego.New(owned, mesa.WithConfig(mesa.Config{Name: "custom", Backend: mesa.FromStream(borrowed), Options: []messaging.Option{messaging.WithName("ignored")}}))
		check(t, err, nil)
		if _, ok := mesa.Get(m, "missing"); ok {
			t.Fatal("unexpected component")
		}
		a, b := mesa.MustGet(m), mesa.MustGet(m, "custom")
		check(t, a.CheckReady(t.Context()), messaging.ErrRuntimeNotStarted)
		if run {
			start(t, m)
		}
		check(t, m.Shutdown(t.Context()), nil)
		_, err = a.Publish(t.Context(), "orders", messaging.Message{Type: "test"})
		check(t, err, messaging.ErrStreamClosed)
		publish(t, b)
		if strings.Contains(metrics(m), "wego_messaging_") {
			t.Fatal("unexpected instrumentation")
		}
	}
}

type observer func(messaging.Event)

func (f observer) Observe(e messaging.Event) { f(e) }

func TestMetricsTracingAndRetry(t *testing.T) {
	var published atomic.Int32
	custom := observer(func(e messaging.Event) {
		if e.Kind == messaging.EventPublish {
			published.Add(1)
			panic("independent observer")
		}
	})
	done := make(chan struct{})
	sub := messaging.Subscription{Topic: "orders", Group: "g", Retry: messaging.RetryPolicy{Backoff: []time.Duration{0}},
		Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
			if baggage.FromContext(ctx).Member("tenant").Value() != "one" || trace.SpanContextFromContext(ctx).TraceID() != (trace.TraceID{1}) {
				t.Error("lost trace context or baggage")
			}
			if d.Attempt == 1 {
				panic("retry")
			}
			close(done)
			return nil
		})}
	cfg := mesa.Config{Backend: mesa.Memory(), Metrics: true, Tracing: true, Subscriptions: []messaging.Subscription{sub},
		Options: []messaging.Option{messaging.WithObserver(custom), messaging.WithGroupStats(0), messaging.WithErrorHandler(func(messaging.RuntimeError) {})}}
	opt := mesa.WithConfig(cfg)
	cfg.Options[0] = nil
	cfg.Subscriptions[0].Topic = "other"
	sub.Retry.Backoff[0] = time.Hour
	m, err := wego.New(opt, mesa.WithConfig(mesa.Config{Name: "second", Backend: mesa.Memory(), Metrics: true}))
	check(t, err, nil)
	svc := mesa.MustGet(m)
	run := start(t, m)
	check(t, svc.Subscribe(messaging.Subscription{Topic: "after", Handler: sub.Handler}), messaging.ErrRuntimeStarted)
	bag, err := baggage.Parse("tenant=one")
	check(t, err, nil)
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}})
	ctx := trace.ContextWithSpanContext(baggage.ContextWithBaggage(t.Context(), bag), parent)
	_, err = svc.Publish(ctx, "orders", messaging.Message{Type: "created"})
	check(t, err, nil)
	await(t, done)
	publish(t, mesa.MustGet(m, "second"))
	if !m.Readiness(t.Context()).OK {
		t.Fatal("handler panic affected readiness")
	}
	check(t, m.Shutdown(t.Context()), nil)
	check(t, <-run, nil)
	body := metrics(m)
	for _, want := range []string{`wego_messaging_published_total{service="messaging",topic="orders",group="",result="ok"} 1`, `wego_messaging_published_total{service="second"`, `wego_messaging_retries_total{service="messaging"`} {
		if !strings.Contains(body, want) {
			t.Fatal(body)
		}
	}
	if published.Load() != 1 {
		t.Fatal(published.Load())
	}
}

func TestFaultIsolation(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	check(t, err, nil)
	addr, port := ln.Addr().String(), ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	failing, err := memory.New()
	check(t, err, nil)
	failed := make(chan struct{}, 1)
	m, err := wego.New(wego.WithHttpPort(port), wego.WithWegoRPCRegistry(&discovery.Memory{}),
		mesa.WithConfig(mesa.Config{Name: "events", Backend: mesa.FromStream(failing), Options: []messaging.Option{messaging.WithErrorHandler(func(e messaging.RuntimeError) {
			if e.Operation == "receive" {
				failed <- struct{}{}
			}
		})}}),
		mesa.WithConfig(mesa.Config{Backend: mesa.Memory(), Metrics: true}))
	check(t, err, nil)
	srv := m.GetServerByType(transport.HTTP).(*httptransport.Server)
	srv.Addr = addr
	srv.GetEngine().GET("/business", func(c *gin.Context) { c.String(200, "ok") })
	check(t, m.RegisterRPC("orders", rpc.NewMethod("echo", codec.JSON, func(_ context.Context, v *int) (*int, error) { return v, nil })), nil)
	bad, good := mesa.MustGet(m, "events"), mesa.MustGet(m)
	entered, release, handled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	bad.MustSubscribe(messaging.Subscription{Topic: "orders", Concurrency: 2, Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error {
		close(entered)
		<-release
		return nil
	})})
	good.MustSubscribe(messaging.Subscription{Topic: "orders", Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error { close(handled); return nil })})
	run := start(t, m)
	if !m.Readiness(t.Context()).OK {
		t.Fatal("not initially ready")
	}
	publish(t, bad)
	await(t, entered)
	check(t, failing.Close(t.Context()), nil)
	await(t, failed)
	check(t, bad.CheckReady(t.Context()), messaging.ErrRuntimeFailed)
	status := m.Readiness(t.Context())
	if status.OK || status.State != wego.StateRunning || !status.Checks["component.messaging"].OK || status.Checks["component.events"].Error != messaging.ErrRuntimeFailed.Error() {
		t.Fatal(status)
	}
	unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	check(t, bad.Wait(ctx), messaging.ErrStreamClosed)
	publish(t, good)
	await(t, handled)
	for path, want := range map[string]int{"/livez": 200, "/readyz": 503, "/business": 200, "/metrics": 200} {
		req, err := http.NewRequestWithContext(ctx, "GET", "http://"+addr+path, nil)
		check(t, err, nil)
		resp, err := http.DefaultClient.Do(req)
		check(t, err, nil)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		check(t, err, nil)
		if resp.StatusCode != want || strings.Contains(string(body), messaging.ErrStreamClosed.Error()) || (path == "/metrics" && !strings.Contains(string(body), "wego_messaging_published_total")) {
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
	check(t, m.Shutdown(ctx), messaging.ErrStreamClosed)
	check(t, <-run, messaging.ErrStreamClosed)
}

func TestStopDeadlineKeepsResourcesAlive(t *testing.T) {
	entered, canceled, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	m, err := wego.New(mesa.WithConfig(mesa.Config{Backend: mesa.Memory()}))
	check(t, err, nil)
	check(t, m.OnCleanup(func() error { close(closed); return nil }), nil)
	svc := mesa.MustGet(m)
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Handler: messaging.HandlerFunc(func(ctx context.Context, _ *messaging.Delivery) error {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return nil
	})})
	run := start(t, m)
	publish(t, svc)
	await(t, entered)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	check(t, m.Shutdown(ctx), context.DeadlineExceeded)
	await(t, canceled)
	select {
	case <-closed:
		t.Fatal("resource released before handler exited")
	default:
	}
	if m.State() != wego.StateStopping {
		t.Fatal(m.State())
	}
	unblock()
	check(t, <-run, context.DeadlineExceeded)
	await(t, closed)
	check(t, m.Shutdown(t.Context()), context.DeadlineExceeded)
}

type failingStream struct {
	*memory.Stream
	failure error
}

func (s failingStream) Subscribe(context.Context, messaging.ConsumerConfig) (messaging.Consumer, error) {
	return nil, s.failure
}

func TestStartRollback(t *testing.T) {
	backend, err := memory.New()
	check(t, err, nil)
	defer backend.Close(t.Context())
	failure := errors.New("open failed")
	sub := messaging.Subscription{Topic: "t", Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error { return nil })}
	m, err := wego.New(mesa.WithConfig(mesa.Config{Backend: mesa.Memory(), Subscriptions: []messaging.Subscription{sub}}),
		mesa.WithConfig(mesa.Config{Name: "bad", Backend: mesa.FromStream(failingStream{backend, failure}), Subscriptions: []messaging.Subscription{sub}}))
	check(t, err, nil)
	svc := mesa.MustGet(m)
	check(t, m.Run(t.Context()), failure)
	check(t, svc.Wait(t.Context()), nil)
	_, err = svc.Publish(t.Context(), "t", messaging.Message{Type: "event"})
	check(t, err, messaging.ErrStreamClosed)
	check(t, m.Shutdown(t.Context()), nil)
	publish(t, mesa.MustGet(m, "bad"))
}

func TestConcurrentGracefulShutdown(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	m, err := wego.New(mesa.WithConfig(mesa.Config{Backend: mesa.Memory(), Metrics: true}))
	check(t, err, nil)
	svc := mesa.MustGet(m)
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Handler: messaging.HandlerFunc(func(ctx context.Context, _ *messaging.Delivery) error {
		close(entered)
		<-release
		return ctx.Err()
	})})
	run := start(t, m)
	publish(t, svc)
	await(t, entered)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stops := make(chan error, 2)
	for range 2 {
		go func() { stops <- m.Shutdown(ctx) }()
	}
	for m.State() != wego.StateStopping {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case <-stops:
		t.Fatal("early shutdown")
	default:
	}
	unblock()
	for range 2 {
		check(t, <-stops, nil)
	}
	check(t, <-run, nil)
	if !strings.Contains(metrics(m), `operation="ack",result="ok"} 1`) {
		t.Fatal(metrics(m))
	}
}
