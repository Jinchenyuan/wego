// Package routing manages per-service node generations, selection and
// feedback. Callers serialize state access, except for Selection.Run which
// only reads an immutable snapshot and must run outside the caller's lock.
package routing

import (
	"slices"
	"strings"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/balance"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

// State belongs to one service on one client. No state is shared between
// clients configured with the same built-in selector.
type State struct {
	policy       selector.Selector
	outliers     *Outliers
	decay        time.Duration
	report       bool
	trackMethods bool
	nodes        []*Target
	available    candidates
	filtered     candidates
	isolated     map[string]int // number of open method circuits among current targets
	selection    balance.State
	load         []int
}

// Target identifies one registration generation. Only a change of weight
// preserves identity across updates of an existing instance.
type Target struct {
	instance  discovery.Instance
	index     int
	active    int
	retired   bool
	transport circuit
	methods   map[string]*methodState
}

// Index is the position in the current membership, valid only until Update.
func (n *Target) Index() int { return n.index }

func (n *Target) Instance() discovery.Instance { return n.instance }
func (n *Target) Drained() bool                { return n.retired && n.active == 0 }
func (s *State) Len() int                      { return len(s.nodes) }

// Target returns the current generation at index i while holding the lock.
func (s *State) Target(i int) *Target { return s.nodes[i] }

func Decay(policy selector.Selector) time.Duration {
	if choices, ok := policy.(balance.Choices); ok {
		return choices.Decay
	}
	return 0
}

func New(policy selector.Selector, outliers *Outliers, report bool) State {
	decay := Decay(policy)
	return State{policy: policy, outliers: outliers, decay: decay, report: report,
		trackMethods: outliers != nil || decay > 0}
}

// Membership validates and indexes a replacement before taking the client lock.
func Membership(name string, items []discovery.Instance) map[string]discovery.Instance {
	next := make(map[string]discovery.Instance, len(items))
	for _, n := range items {
		if n.Service == name && n.Validate() == nil {
			next[n.ID] = n
		}
	}

	return next
}

// Update consumes next and returns retired generations with no outstanding
// calls. Other retired generations drain on their last release.
func (s *State) Update(next map[string]discovery.Instance) []*Target {
	nodes := make([]*Target, 0, len(next))
	var drained []*Target
	for _, old := range s.nodes {
		n := old.instance
		if replacement, ok := next[n.ID]; ok && replacement.Address == n.Address {
			// Preserve health history across weight changes.
			old.instance = replacement
			nodes = append(nodes, old)
			delete(next, n.ID)
			continue
		}
		old.retired = true
		for name, m := range old.methods {
			if !m.retryAt.IsZero() {
				s.recovered(name)
			}
		}
		if old.Drained() {
			drained = append(drained, old)
		}
	}
	for _, n := range next {
		nodes = append(nodes, &Target{instance: n})
	}
	slices.SortFunc(nodes, func(a, b *Target) int { return strings.Compare(a.instance.ID, b.instance.ID) })
	for i, n := range nodes {
		n.index = i
	}
	s.nodes = nodes
	s.invalidate()
	s.load = nil

	return drained
}

func (s *State) Instances() []discovery.Instance {
	out := make([]discovery.Instance, len(s.nodes))
	for i, n := range s.nodes {
		out[i] = n.instance
	}
	return out
}
