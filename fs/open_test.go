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

func TestOpenErrorPriorityDeadlineShortCircuitOverflowSliceAndChangeKind(t *testing.T) {
	registry.mu.Lock()
	origOpeners := registry.openers
	t.Cleanup(func() {
		registry.mu.Lock()
		registry.openers = origOpeners
		registry.mu.Unlock()
	})
	registry.openers = nil
	registry.mu.Unlock()

	// 1. Concrete backend error (e.g. ErrFSCorrupt from backend #2) wins over
	// prior format-miss errors (ErrFSUnsupportedFormat / ErrFSNotFound), while
	// a later format-miss does NOT overwrite that concrete error.
	corruptErr := svn.NewError(svn.ErrFSCorrupt, "corrupt custom backend header")
	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) {
			return nil, svn.NewError(svn.ErrFSUnsupportedFormat, "not fsfs")
		},
		func(context.Context, string) (FS, error) {
			return nil, svn.NewError(svn.ErrFSNotFound, "missing bdb")
		},
		func(context.Context, string) (FS, error) {
			return nil, corruptErr
		},
		func(context.Context, string) (FS, error) {
			return nil, svn.NewError(svn.ErrFSUnsupportedFormat, "not third backend")
		},
		// 5th opener also exercises len(openers) > inlineOpenerSlots (4).
		func(context.Context, string) (FS, error) {
			return nil, svn.NewError(svn.ErrFSNotFound, "not fifth backend")
		},
	}
	registry.mu.Unlock()

	if _, err := Open(t.Context(), "/repo"); !errors.Is(err, svn.ErrFSCorrupt) || err != corruptErr { //nolint:errorlint // verifying exact opener error preservation
		t.Fatalf("Open(concrete backend error) = %v, want exact %v", err, corruptErr)
	}

	// 2. When all backends return format-miss errors across > inlineOpenerSlots,
	// the first opener's error is preserved.
	firstMiss := svn.NewError(svn.ErrFSUnsupportedFormat, "first miss")
	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) { return nil, firstMiss },
		func(context.Context, string) (FS, error) { return nil, svn.ErrFSNotFound },
		func(context.Context, string) (FS, error) { return nil, svn.ErrFSUnsupportedFormat },
		func(context.Context, string) (FS, error) { return nil, svn.ErrFSNotFound },
		func(context.Context, string) (FS, error) { return nil, svn.ErrFSUnsupportedFormat },
	}
	registry.mu.Unlock()
	if _, err := Open(t.Context(), "/repo"); err != firstMiss { //nolint:errorlint // verifying exact first-miss preservation
		t.Fatalf("Open(all format misses) = %v, want exact %v", err, firstMiss)
	}

	// 3. An opener returning context.DeadlineExceeded (e.g. from an internal
	// sub-operation timeout even while parent ctx is still live) aborts probing
	// immediately without invoking later openers.
	laterInvoked := false
	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) { return nil, context.DeadlineExceeded },
		func(context.Context, string) (FS, error) {
			laterInvoked = true
			return nil, nil
		},
	}
	registry.mu.Unlock()
	if _, err := Open(t.Context(), "/repo"); !errors.Is(err, context.DeadlineExceeded) || laterInvoked {
		t.Fatalf("Open(DeadlineExceeded opener) = (%v, laterInvoked=%v), want (DeadlineExceeded, false)", err, laterInvoked)
	}

	// 4. ChangeKind.Valid and ChangeKind.String cover all defined kinds and reject unknown values.
	for _, validKind := range []ChangeKind{ChangeAdd, ChangeDelete, ChangeModify, ChangeReplace, ChangeReset} {
		if !validKind.Valid() || validKind.String() != string(validKind) {
			t.Fatalf("ChangeKind(%q) = (Valid=%v, String=%q)", validKind, validKind.Valid(), validKind.String())
		}
	}
	for _, invalidKind := range []ChangeKind{"", "copy", "ADD", "modify-file"} {
		if invalidKind.Valid() {
			t.Fatalf("expected ChangeKind(%q).Valid() = false", invalidKind)
		}
	}
}
