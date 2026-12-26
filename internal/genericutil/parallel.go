package genericutil

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// parallelWorkers caps the goroutines of one ParallelEach call. Past eight,
// more readers of a vault gain nothing and only take cores from other work.
const parallelWorkers = 8

// ParallelEach calls fn once for each index in [0,n) from a few goroutines and
// returns when all calls are done. fn must write only to its own index. If fn
// panics, no new call starts and the first panic is raised again on the caller,
// where a recover still works.
func ParallelEach(n int, fn func(i int)) {
	workers := min(runtime.GOMAXPROCS(0), parallelWorkers, n)
	if workers <= 1 {
		for i := range n {
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	var once sync.Once
	var failure any
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					next.Store(int64(n))
					once.Do(func() { failure = fmt.Sprintf("%v\n\n%s", r, debug.Stack()) })
				}
			}()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
	if failure != nil {
		panic(failure)
	}
}
