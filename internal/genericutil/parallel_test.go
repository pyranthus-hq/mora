package genericutil

import (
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
