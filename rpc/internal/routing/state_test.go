package routing

import (
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func TestSelectionSurvivesReorderingOnly(t *testing.T) {
	s := twoTargets(selector.ByID(), nil)
	ctx := selector.WithTarget(t.Context(), "b")
	_, pending, err := s.Pick("get")
	must(t, err)
	snapshot := s.Prepare(pending, "get")
	b := s.Target(1)
	items := s.Instances()[1:]
	s.Update(Membership("svc", items))
	i, err := snapshot.Run(ctx, t.Context())
	must(t, err)
	n, err := s.Confirm(&snapshot, i, "get")
	must(t, err)
	if n != b || n.Index() != 0 {
		t.Fatal("lost generation after ID reorder")
	}
	items[0].Weight++
	s.Update(Membership("svc", items))
	if _, err := s.Confirm(&snapshot, i, "get"); err != discovery.ErrUnavailable {
		t.Fatalf("accepted obsolete weight: %v", err)
	}
}

func TestDisconnectIgnoresLateFeedback(t *testing.T) {
	s := New(selector.Adaptive(), detector(), true)
	node := discovery.Instance{ID: "a", Service: "svc", Address: "localhost:1234"}
	s.Update(Membership("svc", []discovery.Instance{node}))
	r, err := s.take("m")
	must(t, err)
	events := s.Disconnect(r.Target, "heartbeat")
	if len(events) != 1 || events[0].Kind != RouteIsolated || events[0].Reason != "heartbeat" {
		t.Fatal(events)
	}
	r.RTT = time.Second
	if events := s.Release(&r, Reached); len(events) != 0 {
		t.Fatal(events)
	}
	h := s.Health(0, "m", time.Now())
	if h.Transport.State != Open || h.PeakEWMA != 0 || h.InFlight != 0 || r.transport.epoch != 1 {
		t.Fatal(h)
	}
	node.Address = "localhost:5678"
	s.Update(Membership("svc", []discovery.Instance{node}))
	if events := s.Disconnect(r.Target, "disconnect"); len(events) != 0 {
		t.Fatal(events)
	}
	if h := s.Health(0, "m", time.Now()); h.MethodTracked || h.Transport.State != Closed || s.Target(0).methods != nil {
		t.Fatalf("replacement inherited state: %+v", h)
	}
}
