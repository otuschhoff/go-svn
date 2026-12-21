package server

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"
)

func TestConfigPoolClearsInflightOnPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pool configPool[int]
		file := configData{stamp: configStamp{modified: 1}}
		started := make(chan struct{})
		release := make(chan struct{})

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				_ = recover()
			}()
			_, _ = pool.get(file, configData{}, func() (*int, error) {
				close(started)
				<-release
				panic("sensitive parse failure")
			})
		}()

		<-started
		waiterDone := make(chan error, 1)
		go func() {
			_, err := pool.get(file, configData{}, func() (*int, error) {
				t.Error("waiter should coalesce with inflight call")
				return nil, nil
			})
			waiterDone <- err
		}()

		// Wait until the waiter goroutine is durably blocked on <-call.done.
		synctest.Wait()
		close(release)
		wg.Wait()

		waiterErr := <-waiterDone
		if !errors.Is(waiterErr, errConfigParseAborted) {
			t.Fatalf("waiter error = %v, want %v", waiterErr, errConfigParseAborted)
		}

		want := 42
		got, err := pool.get(file, configData{}, func() (*int, error) {
			return &want, nil
		})
		if err != nil || got == nil || *got != want {
			t.Fatalf("subsequent get = (%v, %v), want (%d, nil)", got, err, want)
		}
	})
}
