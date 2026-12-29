package routing

import (
	"fmt"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func TestPeakEWMA(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p peakEWMA
		p.observe(time.Now(), time.Millisecond, time.Second)
		p.observe(time.Now(), 100*time.Millisecond, time.Second)
		if p.value != 1e8 {
			t.Fatal(p)
		}
		time.Sleep(time.Second)
		if got := p.score(time.Now(), time.Second, 2); math.Abs(got-3e8/math.E) > 1 {
			t.Fatal(got)
		}
		p.observe(time.Now(), time.Millisecond, time.Second)
		if math.Abs(p.value-(1e6+99e6/math.E)) > 1 {
			t.Fatal(p)
		}
		time.Sleep(100 * time.Second)
		if p.score(time.Now(), time.Second, 0) != 1 {
			t.Fatal("idle estimate did not decay")
		}
		p.observe(time.Now(), 2*time.Millisecond, time.Second)
		if math.Abs(p.value-2e6) > 1 {
			t.Fatal(p)
		}
	})
}

func twoTargets(policy selector.Selector, outliers *Outliers) *State {
	s := New(policy, outliers, false)
	s.Update(Membership("svc", []discovery.Instance{
		{Service: "svc", ID: "a", Address: "localhost:1234"},
		{Service: "svc", ID: "b", Address: "localhost:5678", Weight: 100},
	}))
	return &s
}

func TestP2CReservation(t *testing.T) {
	s := twoTargets(selector.P2C(), nil)
	a, err := s.take("get")
	must(t, err)
	for range 100 {
		b, err := s.take("other")
		must(t, err)
		if b.Target == a.Target || b.method != nil || b.methods != nil {
			t.Fatal("P2C must use only instance load")
		}
		s.finish(b, Reached)
	}
	s.finish(a, Reached)
}

func TestAdaptiveSampling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := selector.Adaptive(selector.WithDecay(-time.Second))
		s := twoTargets(policy, nil)
		if s.decay != 10*time.Second || s.outliers != nil {
			t.Fatal("bad defaults")
		}
		take := func() Reservation {
			t.Helper()
			r, err := s.take("m")
			must(t, err)
			return r
		}
		slow, fast := take(), take()
		if fast.Target == slow.Target {
			t.Fatal("missing first sample")
		}
		fast.RTT = time.Millisecond
		s.finish(fast, Reached)
		pending := take()
		if pending.Target != fast.Target {
			t.Fatal("piled onto cold target")
		}
		s.finish(pending, Neutral)
		slow.RTT = 10 * time.Millisecond
		s.finish(slow, Reached)
		// Explore occasionally, and switch preference when the fast
		// endpoint has enough outstanding work on a different method.
		checkPreference := func(want *Target) {
			t.Helper()
			var other int
			for range 4096 {
				r := take()
				if r.Target != want {
					other++
				}
				s.finish(r, Neutral)
			}
			if other == 0 || other > 150 {
				t.Fatalf("unexpected exploration: %d", other)
			}
		}
		checkPreference(fast.Target)
		var held []Reservation
		for range 12 {
			held = append(held, s.Reserve(fast.Target, "other"))
		}
		checkPreference(slow.Target)
		for _, r := range held {
			r.RTT = time.Second
			s.finish(r, Reached)
		}
		checkPreference(fast.Target)
		if fast.method.active != 0 || fast.active != 0 || fast.method.latency.value != 1e6 {
			t.Fatal("method interference")
		}
		ns := twoTargets(policy, nil)
		r, err := ns.take("m")
		must(t, err)
		if r.method.latency.value != 0 {
			t.Fatal("selector leaked state")
		}
		ns.finish(r, Neutral)
		// Changes of weight retain history. Replacements do not.
		items := []discovery.Instance{slow.instance, fast.instance}
		items[0].Weight++
		s.Update(Membership("svc", items))
		if slow.retired || slow.method.latency.value != 1e7 {
			t.Fatal("lost latency")
		}
		items[0].Address = "localhost:7890"
		s.Update(Membership("svc", items))
		fresh := take()
		if !slow.retired || fresh.instance.ID != slow.instance.ID || fresh.method.latency.value != 0 {
			t.Fatal("stale replacement latency")
		}
		s.finish(fresh, Neutral)
	})
}

func TestAdaptiveProbeRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := twoTargets(selector.Adaptive(), detector())
		take := func() Reservation {
			t.Helper()
			r, err := s.take("m")
			must(t, err)
			return r
		}
		a, b := take(), take()
		old := s.Reserve(a.Target, "m")
		b.RTT = time.Millisecond
		s.finish(b, Reached)
		a.RTT = 100 * time.Millisecond
		s.finish(a, Timeout)
		if a.method.latency.value != 1e8 {
			t.Fatal("timeout not recorded")
		}
		other := take()
		if other.Target == a.Target {
			t.Fatal("isolated target selected")
		}
		s.finish(other, Reached)
		time.Sleep(time.Second)
		for range 2 {
			probe := take()
			if probe.Target != a.Target {
				t.Fatal("stale score starved probe")
			}
			held := take()
			if held.Target == a.Target {
				t.Fatal("exceeded half-open limit")
			}
			s.finish(held, Reached)
			probe.RTT = 2 * time.Millisecond
			s.finish(probe, Reached)
		}
		old.RTT = time.Second
		s.finish(old, Reached)
		if a.method.latency.value != 2e6 || !a.method.retryAt.IsZero() {
			t.Fatal(a.method)
		}
	})
}

func TestAdaptiveNeutralSamples(t *testing.T) {
	s := twoTargets(selector.Adaptive(), nil)
	a, b := s.nodes[0], s.nodes[1]
	observe := func(health Outcome, RTT time.Duration) {
		r := s.Reserve(a, "get")
		r.RTT = RTT
		s.finish(r, health)
	}
	observe(Neutral, time.Second)
	if a.methods["get"].latency.value != 0 {
		t.Fatal("unknown result used as a sample")
	}
	// A peer that always rejects calls should not retain first-sample priority.
	r := s.Reserve(b, "get")
	r.RTT = time.Millisecond
	s.finish(r, Reached)
	held := s.Reserve(a, "other")
	if got := s.pickPair(s.nodes, "get"); got != b {
		t.Fatal("rejected peer got cold priority")
	}
	s.finish(held, Neutral)
	observe(Timeout, 20*time.Millisecond)
	observe(Timeout, time.Millisecond)
	if a.methods["get"].latency.value < 1.9e7 {
		t.Fatal("short timeout erased a recent peak")
	}
	a.methods["get"].latency.updated = time.Now().Add(-time.Hour)
	observe(Timeout, 5*time.Millisecond)
	if a.methods["get"].latency.value != 5e6 {
		t.Fatal("stale peak masked recent timeout")
	}
}

func TestAdaptiveCapacityFallback(t *testing.T) {
	s := twoTargets(selector.Adaptive(), nil)
	a, b := s.nodes[0], s.nodes[1]
	for i := range maxMethodCircuits {
		a.track(fmt.Sprint(i)).active++
	}
	r := s.Reserve(b, "overflow")
	r.RTT = time.Millisecond
	s.finish(r, Reached)
	a.active = maxMethodCircuits
	if s.pickPair(s.nodes, "overflow") != b {
		t.Fatal("untracked name favored over idle peer")
	}
	r = s.Reserve(a, "overflow")
	r.RTT = time.Second
	s.finish(r, Reached)
	if r.method != nil || len(a.methods) != maxMethodCircuits || b.methods["overflow"].latency.value != 1e6 {
		t.Fatal("untracked result leaked into another method")
	}
}
