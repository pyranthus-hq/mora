package genericutil

import (
	"strings"
	"sync/atomic"
	"testing"
)

func TestParallelEachCallsEveryIndexOnce(t *testing.T) {
	for _, n := range []int{0, 1, 7, 1000} {
		seen := make([]atomic.Int32, n)
		ParallelEach(n, func(i int) { seen[i].Add(1) })
		for i := range seen {
			if got := seen[i].Load(); got != 1 {
				t.Fatalf("n=%d index %d: %d calls", n, i, got)
			}
		}
	}
}

// A panic in a worker must reach the caller, whose recover would never see it
// on another goroutine: the whole process would stop.
func TestParallelEachRaisesAPanicOnTheCaller(t *testing.T) {
	defer func() {
		if r, ok := recover().(string); !ok || !strings.HasPrefix(r, "bad index") {
			t.Fatalf("recovered %q", r)
		}
	}()
	ParallelEach(1000, func(i int) {
		if i >= 3 {
			panic("bad index")
		}
	})
	t.Fatal("ParallelEach returned")
}
