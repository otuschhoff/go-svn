package servers

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNextTCPPollDelayExponentialBackoffAndCap(t *testing.T) {
	t.Parallel()
	want := []time.Duration{
		time.Millisecond,
		2 * time.Millisecond,
		4 * time.Millisecond,
		8 * time.Millisecond,
		16 * time.Millisecond,
		25 * time.Millisecond,
		25 * time.Millisecond,
	}
	var cur time.Duration
	for i, w := range want {
		cur = nextTCPPollDelay(cur)
		if cur != w {
			t.Fatalf("step %d: nextTCPPollDelay = %v, want %v", i, cur, w)
		}
	}
}

func TestWaitForTCPRetryScheduleIsDeterministic(t *testing.T) {
	t.Parallel()
	wantDelays := []time.Duration{
		time.Millisecond,
		2 * time.Millisecond,
		4 * time.Millisecond,
		8 * time.Millisecond,
		16 * time.Millisecond,
		25 * time.Millisecond,
		25 * time.Millisecond,
	}
	proc := &process{
		done:   make(chan struct{}),
		output: &lockedBuffer{},
	}
	var attempts int
	var gotDelays []time.Duration
	fired := make(chan time.Time, 1)
	err := proc.waitForTCPWith(
		"127.0.0.1:1",
		time.Minute,
		func(_ context.Context, _ string) bool {
			attempts++
			return attempts > len(wantDelays)
		},
		func(d time.Duration) <-chan time.Time {
			gotDelays = append(gotDelays, d)
			fired <- time.Now()
			return fired
		},
	)
	if err != nil {
		t.Fatalf("waitForTCPWith: %v", err)
	}
	if attempts != len(wantDelays)+1 {
		t.Fatalf("dial attempts = %d, want %d", attempts, len(wantDelays)+1)
	}
	if !slices.Equal(gotDelays, wantDelays) {
		t.Fatalf("waitForTCP retry delays = %v, want %v", gotDelays, wantDelays)
	}
}

func TestWaitForTCPFastBackoffEarlyExitAndTimeout(t *testing.T) {
	t.Parallel()

	// 1. Delayed listener binding after 3ms wakes waitForTCP well below the old
	// 25ms fixed poll interval.
	addr, port, err := reserveAddress("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	proc := &process{
		done:   make(chan struct{}),
		output: &lockedBuffer{},
	}
	var ln net.Listener
	doneListen := make(chan struct{})
	go func() {
		defer close(doneListen)
		time.Sleep(3 * time.Millisecond)
		var lErr error
		ln, lErr = (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:"+port)
		if lErr == nil {
			go func() {
				c, aErr := ln.Accept()
				if aErr == nil {
					_ = c.Close()
				}
			}()
		}
	}()
	t0 := time.Now()
	err = proc.waitForTCP(addr, 2*time.Second)
	elapsed := time.Since(t0)
	<-doneListen
	if ln != nil {
		_ = ln.Close()
	}
	if err != nil {
		t.Fatalf("waitForTCP(delayed bind): %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("waitForTCP took %v, expected prompt backoff wakeup", elapsed)
	}

	// 2. Process exiting before listening surfaces process exit error and output.
	exited := &process{
		done:   make(chan struct{}),
		output: &lockedBuffer{},
		err:    errors.New("boom"),
	}
	_, _ = exited.output.Write([]byte("fatal config error"))
	close(exited.done)
	closedAddr, _, err := reserveAddress("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	exitErr := exited.waitForTCP(closedAddr, time.Second)
	if exitErr == nil || !strings.Contains(exitErr.Error(), "process exited before listening") || !strings.Contains(exitErr.Error(), "fatal config error") {
		t.Fatalf("waitForTCP(exited) = %v, want process exit diagnostic", exitErr)
	}

	// 3. Timeout expires cleanly when process stays alive without binding.
	neverListen := &process{
		done:   make(chan struct{}),
		output: &lockedBuffer{},
	}
	timeoutErr := neverListen.waitForTCP(closedAddr, 15*time.Millisecond)
	if !errors.Is(timeoutErr, context.DeadlineExceeded) {
		t.Fatalf("waitForTCP(timeout) = %v, want DeadlineExceeded", timeoutErr)
	}
}
