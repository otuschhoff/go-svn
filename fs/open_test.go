package fs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

type typedNilFSCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilFSCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilFSCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilFSCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilFSCtx) Value(key any) any           { return c.parent.Value(key) }

type (
	typedNilFuncFSCtx  func()
	typedNilSliceFSCtx []byte
	typedNilMapFSCtx   map[string]any
	typedNilChanFSCtx  chan struct{}
)

func (typedNilFuncFSCtx) Deadline() (time.Time, bool)  { return time.Time{}, false }
func (typedNilFuncFSCtx) Done() <-chan struct{}        { return nil }
func (typedNilFuncFSCtx) Err() error                   { return nil }
func (typedNilFuncFSCtx) Value(any) any                { return nil }
func (typedNilSliceFSCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (typedNilSliceFSCtx) Done() <-chan struct{}       { return nil }
func (typedNilSliceFSCtx) Err() error                  { return nil }
func (typedNilSliceFSCtx) Value(any) any               { return nil }
func (typedNilMapFSCtx) Deadline() (time.Time, bool)   { return time.Time{}, false }
func (typedNilMapFSCtx) Done() <-chan struct{}         { return nil }
func (typedNilMapFSCtx) Err() error                    { return nil }
func (typedNilMapFSCtx) Value(any) any                 { return nil }
func (typedNilChanFSCtx) Deadline() (time.Time, bool)  { return time.Time{}, false }
func (typedNilChanFSCtx) Done() <-chan struct{}        { return nil }
func (typedNilChanFSCtx) Err() error                   { return nil }
func (typedNilChanFSCtx) Value(any) any                { return nil }

func TestOpenContextNilNULAndCoalescedSnapshot(t *testing.T) {
	registry.mu.Lock()
	origOpeners := registry.openers
	t.Cleanup(func() {
		registry.mu.Lock()
		registry.openers = origOpeners
		registry.mu.Unlock()
	})
	registry.openers = nil
	registry.mu.Unlock()

	// Empty registry returns ErrFSUnsupportedFormat.
	if _, err := Open(t.Context(), "/repo"); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("Open(empty registry) = %v, want ErrFSUnsupportedFormat", err)
	}

	// RegisterOpener(nil) panics as documented.
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		RegisterOpener(nil)
	}()
	if !panicked {
		t.Fatal("expected RegisterOpener(nil) to panic")
	}

	// NUL byte in path fails closed before invoking openers.
	calls := 0
	var gotBackground bool
	errFirst := errors.New("backend-1 miss")
	RegisterOpener(func(ctx context.Context, _ string) (FS, error) {
		calls++
		gotBackground = ctx == context.Background()
		if ctx == nil {
			t.Error("opener received nil ctx")
		}
		return nil, errFirst
	})
	if _, err := Open(t.Context(), "bad\x00path"); !errors.Is(err, svn.ErrFSPathSyntax) || calls != 0 {
		t.Fatalf("Open(NUL path) = (%v, calls=%d), want (ErrFSPathSyntax, 0)", err, calls)
	}

	// Nil and typed-nil contexts (pointer, func, slice, map, chan) must normalize
	// directly to context.Background(), while non-nil values pass through intact.
	var nilCtx context.Context
	var typedNil *typedNilFSCtx
	var typedNilIface context.Context = typedNil
	for _, tc := range []context.Context{
		nilCtx,
		typedNilIface,
		typedNilFuncFSCtx(nil),
		typedNilSliceFSCtx(nil),
		typedNilMapFSCtx(nil),
		typedNilChanFSCtx(nil),
	} {
		if norm := nonNilFSContext(tc); norm != context.Background() {
			t.Fatalf("nonNilFSContext(%T nil) = %#v, want context.Background()", tc, norm)
		}
		gotBackground = false
		if _, err := Open(tc, "/repo"); !errors.Is(err, errFirst) {
			t.Fatalf("Open(%T nil) = %v, want %v", tc, err, errFirst)
		}
		if !gotBackground {
			t.Fatalf("Open(%T nil) did not forward context.Background() to opener", tc)
		}
	}
	for _, nonNil := range []context.Context{
		typedNilFuncFSCtx(func() {}),
		typedNilSliceFSCtx{1},
		typedNilMapFSCtx{"k": 1},
		make(typedNilChanFSCtx),
	} {
		if norm := nonNilFSContext(nonNil); norm == context.Background() {
			t.Fatalf("nonNilFSContext(%T non-nil) unexpectedly replaced valid ctx with context.Background()", nonNil)
		}
	}

	// Mid-loop cancellation between registered openers returns exact context.Canceled.
	midCtx, midCancel := context.WithCancel(t.Context())
	defer midCancel()
	secondCalled := false
	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) {
			midCancel()
			return nil, errFirst
		},
		func(context.Context, string) (FS, error) {
			secondCalled = true
			return nil, nil
		},
	}
	registry.mu.Unlock()
	if _, err := Open(midCtx, "/repo"); err != context.Canceled || secondCalled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("Open(mid-canceled) = (%v, secondCalled=%v), want (context.Canceled, false)", err, secondCalled)
	}

	// Inline opener snapshot does 0 heap allocations on a successful backend hit.
	registry.mu.Lock()
	registry.openers = []Opener{func(context.Context, string) (FS, error) { return nil, nil }}
	registry.mu.Unlock()
	ctx := t.Context()
	allocs := testing.AllocsPerRun(50, func() {
		if _, err := Open(ctx, "/repo"); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("Open(hit) allocs/op = %v, want 0", allocs)
	}
}
