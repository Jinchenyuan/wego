package routing

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func detector() *Outliers {
	return &Outliers{Failures: 1, Probes: 1, Successes: 2, Initial: 500 * time.Millisecond, Maximum: 30 * time.Second}
}

func oneTarget(d *Outliers) *State {
	s := New(selector.RoundRobin(), d, false)
	s.Update(Membership("svc", []discovery.Instance{{Service: "svc", ID: "a", Address: "localhost:1234"}}))
	return &s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (s *State) take(method string) (Reservation, error) {
	n, pending, err := s.Pick(method)
	if err != nil {
		return Reservation{}, err
	}
	if pending != nil {
		panic("expected context-free policy")
	}
	return s.Reserve(n, method), nil
}

func (s *State) finish(r Reservation, result Outcome) { s.Release(&r, result) }

func TestOutlierTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := detector()
		d.Failures, d.Maximum = 3, 1500*time.Millisecond
		s := oneTarget(d)
		pick := func(method string) Reservation {
			t.Helper()
			r, err := s.take(method)
			must(t, err)
			return r
		}
		blocked := func(method string) {
			t.Helper()
			if _, err := s.take(method); err != discovery.ErrUnavailable {
				t.Fatalf("%s: %v", method, err)
			}
		}
		for _, health := range []Outcome{Timeout, Timeout, Reached, Timeout, Neutral, Timeout} {
			s.finish(pick("get"), health)
		}
		late := pick("get")
		s.finish(pick("get"), Timeout)
		m := late.method
		s.finish(late, Reached)
		for _, want := range []time.Duration{500 * time.Millisecond, time.Second, 1500 * time.Millisecond, 1500 * time.Millisecond} {
			blocked("get")
			s.finish(pick("other"), Reached)
			blocked("get")
			delay := time.Until(m.retryAt)
			if m.cooldown != want || delay < want*4/5 || delay > min(want*6/5, s.outliers.Maximum) {
				t.Fatal(m.cooldown, delay)
			}
			time.Sleep(delay)
			probe := pick("get")
			blocked("get")
			s.finish(probe, Neutral)
			s.finish(pick("get"), Reached)
			probe = pick("get")
			blocked("get")
			s.finish(probe, Timeout)
		}
		time.Sleep(time.Until(m.retryAt))
		for range 2 {
			s.finish(pick("get"), Reached)
		}
		if !m.retryAt.IsZero() || m.cooldown != 0 || len(s.isolated) != 0 {
			t.Fatal(m)
		}
		a, b := pick("get"), pick("other")
		s.finish(a, Failed)
		s.finish(b, Reached)
		blocked("get")
		blocked("other")
		time.Sleep(time.Until(a.transport.retryAt))
		probe := pick("other")
		blocked("get")
		s.finish(probe, Reached)
		s.finish(pick("get"), Reached)
		if !a.transport.retryAt.IsZero() {
			t.Fatal(a.transport)
		}
	})
}

func TestOutlierBoundedMethods(t *testing.T) {
	s := oneTarget(detector())
	call := func(method string, health Outcome) Reservation {
		r, err := s.take(method)
		must(t, err)
		s.finish(r, health)
		return r
	}
	held, err := s.take("held")
	must(t, err)
	for i := range maxMethodCircuits - 1 {
		call(fmt.Sprint(i), Timeout)
	}
	if call("overflow", Reached).method != nil || len(held.methods) != maxMethodCircuits {
		t.Fatal("evicted protected state")
	}
	s.finish(held, Reached)
	if call("new", Reached).method == nil || held.methods["held"] != nil || len(held.methods) != maxMethodCircuits {
		t.Fatal("failed to reclaim idle state")
	}
}

func TestOutlierMethodSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := oneTarget(detector())
		items := []discovery.Instance{s.nodes[0].instance, {Service: "svc", ID: "b", Address: "localhost:5678"}}
		s.Update(Membership("svc", items))
		for range 2 {
			r, err := s.take("slow")
			must(t, err)
			s.finish(r, Timeout)
		}
		if s.isolated["slow"] != 2 {
			t.Fatal(s.isolated)
		}
		base := s.available.nodes
		for _, method := range []string{"fast", "ping", "fast"} {
			if _, err := s.take("slow"); err != discovery.ErrUnavailable {
				t.Fatal(err)
			}
			r, err := s.take(method)
			must(t, err)
			s.finish(r, Reached)
			if len(s.available.nodes) != 2 || &s.available.nodes[0] != &base[0] {
				t.Fatal("healthy snapshot rebuilt")
			}
		}
		// Late completion on a replaced address must not mask the other
		// instance's open circuit or carry over to the new generation.
		time.Sleep(time.Second)
		probe, err := s.take("slow")
		must(t, err)
		for i := range items {
			if items[i].ID == probe.instance.ID {
				items[i].Address = "localhost:9001"
			}
		}
		s.Update(Membership("svc", items))
		s.finish(probe, Timeout)
		if s.isolated["slow"] != 1 || !probe.retired {
			t.Fatal(s.isolated)
		}
	})
}
