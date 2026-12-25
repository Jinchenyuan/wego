package balance

import (
	"testing"

	"github.com/Jinchenyuan/wego/rpc/discovery"
)

func TestPair(t *testing.T) {
	if a, b := Pair(1); a != 0 || b != 0 {
		t.Fatal(a, b)
	}
	for _, n := range []int{2, 3, 8, 32, 128} {
		for range 1000 {
			a, b := Pair(n)
			if a < 0 || b < 0 || a >= n || b >= n || a == b {
				t.Fatal(n, a, b)
			}
		}
	}
}

func TestChoicesWithoutFeedback(t *testing.T) {
	ns := []discovery.Instance{{ID: "a", Weight: 100}, {ID: "b"}}
	ctx := WithInfo(t.Context(), Info{Active: map[string]int{"a": 4, "b": 1}})
	for _, policy := range []Choices{{}, {Decay: 1}} {
		for range 100 {
			got, err := policy.Select(ctx, ns)
			if err != nil || got != ns[1] {
				t.Fatal(got, err)
			}
		}
		got, err := policy.Select(ctx, ns[:1])
		if err != nil || got != ns[0] {
			t.Fatal(got, err)
		}
	}
}
