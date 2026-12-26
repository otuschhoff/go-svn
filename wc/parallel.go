package wc

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
)

// maxWCWorkers bounds concurrent filesystem I/O workers across status, crawl,
// commit pristine writes, and work-queue materialization.
const maxWCWorkers = 8

// runParallel executes fn(0..n-1) across up to min(GOMAXPROCS, maxWCWorkers, n)
// goroutines using lock-free index claiming, stopping early when ctx is
// canceled. When only one worker is selected, fn runs inline on the caller.
func runParallel(ctx context.Context, n int, fn func(i int)) {
	if n <= 0 || fn == nil {
		return
	}
	ctx = nonNilContext(ctx)
	workers := min(runtime.GOMAXPROCS(0), maxWCWorkers, n)
	if workers <= 1 {
		for i := range n {
			if ctx.Err() != nil {
				return
			}
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for ctx.Err() == nil {
				idx := int(next.Add(1) - 1)
				if idx >= n {
					return
				}
				fn(idx)
			}
		})
	}
	wg.Wait()
}
