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

type stubFSHandle struct {
	FS
	closed bool
}

func (s *stubFSHandle) Close() error {
	s.closed = true
	return nil
}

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
		if !isNilFSValue(tc) {
			t.Fatalf("isNilFSValue(%T nil) = false, want true", tc)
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
		if isNilFSValue(nonNil) {
			t.Fatalf("isNilFSValue(%T non-nil) = true, want false", nonNil)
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

	// Inline opener snapshot does 0 heap allocations on a successful backend hit
	// for both untyped nil stubs and concrete *FS pointers.
	stub := &stubFSHandle{}
	for _, hitOpener := range []Opener{
		func(context.Context, string) (FS, error) { return nil, nil },
		func(context.Context, string) (FS, error) { return stub, nil },
	} {
		registry.mu.Lock()
		registry.openers = []Opener{hitOpener}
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

	// A buggy Opener returning a typed-nil FS alongside a nil error is rejected
	// proactively with ErrFSGeneral rather than leaking a non-nil FS interface
	// wrapping a nil pointer.
	var typedNilFS *stubFSHandle
	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) { return typedNilFS, nil },
	}
	registry.mu.Unlock()
	if got, err := Open(t.Context(), "/repo"); got != nil || !errors.Is(err, svn.ErrFSGeneral) {
		t.Fatalf("Open(typed-nil FS) = (%#v, %v), want (nil, ErrFSGeneral)", got, err)
	}

	// An unexpected panic inside a registered Opener is recovered into a
	// concrete ErrFSGeneral failure rather than crashing the caller, while a
	// subsequent matching backend still succeeds.
	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) { return nil, svn.ErrFSNotFound },
		func(context.Context, string) (FS, error) { panic("corrupt plugin state") },
		func(context.Context, string) (FS, error) { return nil, svn.ErrFSUnsupportedFormat },
	}
	registry.mu.Unlock()
	if got, err := Open(t.Context(), "/repo"); got != nil || !errors.Is(err, svn.ErrFSGeneral) {
		t.Fatalf("Open(panicking opener, all fail) = (%#v, %v), want (nil, ErrFSGeneral)", got, err)
	}

	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) { panic("first backend crashed") },
		func(context.Context, string) (FS, error) { return stub, nil },
	}
	registry.mu.Unlock()
	if got, err := Open(t.Context(), "/repo"); err != nil || got != stub {
		t.Fatalf("Open(panicking opener followed by hit) = (%#v, %v), want (stub, nil)", got, err)
	}

	// panic(nil) (Go 1.21+ *runtime.PanicNilError) and leaked io.Closer handles
	// returned alongside a non-nil error are both handled cleanly.
	leaked := &stubFSHandle{}
	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) { return leaked, svn.ErrFSNotFound },
		func(context.Context, string) (FS, error) { panic(nil) }, //nolint:govet // intentionally testing Go 1.21+ panic(nil) recovery
	}
	registry.mu.Unlock()
	if got, err := Open(t.Context(), "/repo"); got != nil || !errors.Is(err, svn.ErrFSGeneral) {
		t.Fatalf("Open(leaked closer + panic(nil)) = (%#v, %v), want (nil, ErrFSGeneral)", got, err)
	}
	if !leaked.closed {
		t.Fatal("expected non-nil io.Closer returned alongside opener error to be closed")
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

	// 2b. ErrFSUnsupportedFormat and ErrFSUnknownFSType beat a prior opener's
	// ErrFSNotFound regardless of registration order, while ties keep the first.
	unsupportedFmtErr := svn.NewError(svn.ErrFSUnsupportedFormat, "unsupported FSFS format 99")
	unknownTypeErr := svn.NewError(svn.ErrFSUnknownFSType, "unknown FS type 'bdb'")
	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) {
			return nil, svn.NewError(svn.ErrFSNotFound, "missing backend 1")
		},
		func(context.Context, string) (FS, error) { return nil, unsupportedFmtErr },
		func(context.Context, string) (FS, error) { return nil, unknownTypeErr },
		func(context.Context, string) (FS, error) {
			return nil, svn.NewError(svn.ErrFSNotFound, "missing backend 4")
		},
	}
	registry.mu.Unlock()
	if _, err := Open(t.Context(), "/repo"); err != unsupportedFmtErr { //nolint:errorlint // verifying exact specificity winner
		t.Fatalf("Open(NotFound then UnsupportedFormat) = %v, want exact %v", err, unsupportedFmtErr)
	}

	registry.mu.Lock()
	registry.openers = []Opener{
		func(context.Context, string) (FS, error) {
			return nil, svn.NewError(svn.ErrFSNotFound, "missing backend 1")
		},
		func(context.Context, string) (FS, error) { return nil, unknownTypeErr },
	}
	registry.mu.Unlock()
	if _, err := Open(t.Context(), "/repo"); err != unknownTypeErr { //nolint:errorlint // verifying exact specificity winner
		t.Fatalf("Open(NotFound then UnknownFSType) = %v, want exact %v", err, unknownTypeErr)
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

type stubOptimalDirOrderRoot struct {
	Root
}

func (*stubOptimalDirOrderRoot) OptimalDirOrder(_ context.Context, _ string, names []string) error {
	for i, j := 0, len(names)-1; i < j; i, j = i+1, j-1 {
		names[i], names[j] = names[j], names[i]
	}
	return nil
}

func TestOptimalDirOrderRootCapability(t *testing.T) {
	t.Parallel()
	var rootIface Root = &stubOptimalDirOrderRoot{}
	opt, ok := rootIface.(OptimalDirOrderRoot)
	if !ok {
		t.Fatal("expected stubOptimalDirOrderRoot to implement OptimalDirOrderRoot")
	}
	names := []string{"alpha", "beta", "gamma"}
	if err := opt.OptimalDirOrder(t.Context(), "/", names); err != nil {
		t.Fatal(err)
	}
	if names[0] != "gamma" || names[1] != "beta" || names[2] != "alpha" {
		t.Fatalf("OptimalDirOrder reordered names = %v, want [gamma beta alpha]", names)
	}
}

type stubMetadataRoot struct {
	Root
}

func (*stubMetadataRoot) CopiedFrom(context.Context, string) (svn.Revnum, string, error) {
	return 3, "/trunk/a.txt", nil
}

func (*stubMetadataRoot) CompareNode(_ context.Context, _ string, other Root, _ string, checkRepKeys bool) (bool, bool, bool, error) {
	if _, ok := other.(*stubMetadataRoot); !ok {
		return false, false, false, nil
	}
	return true, checkRepKeys, true, nil
}

func (*stubMetadataRoot) StoredFileInfo(context.Context, string) (*svn.Checksum, *svn.Checksum, int64, bool, error) {
	md5Empty, sha1Empty := svn.EmptyMD5, svn.EmptySHA1
	return &md5Empty, &sha1Empty, 0, true, nil
}

func TestNodeMetadataRootCapabilities(t *testing.T) {
	t.Parallel()
	var rootIface Root = &stubMetadataRoot{}
	rev, src, err := rootIface.(CopiedFromRoot).CopiedFrom(t.Context(), "/branch/a.txt")
	if err != nil || rev != 3 || src != "/trunk/a.txt" {
		t.Fatalf("CopiedFrom = (%d, %q, %v)", rev, src, err)
	}
	related, unchanged, matched, err := rootIface.(NodeComparatorRoot).CompareNode(t.Context(), "/a", &stubMetadataRoot{}, "/a", true)
	if err != nil || !matched || !related || !unchanged {
		t.Fatalf("CompareNode(same backend) = (%v, %v, %v, %v)", related, unchanged, matched, err)
	}
	_, _, matched, err = rootIface.(NodeComparatorRoot).CompareNode(t.Context(), "/a", &stubOptimalDirOrderRoot{}, "/a", true)
	if err != nil || matched {
		t.Fatalf("CompareNode(foreign backend) = (matched=%v, err=%v), want (false, nil)", matched, err)
	}
	md5Sum, sha1Sum, size, complete, err := rootIface.(StoredFileInfoRoot).StoredFileInfo(t.Context(), "/empty")
	if err != nil || !complete || size != 0 || md5Sum == nil || sha1Sum == nil {
		t.Fatalf("StoredFileInfo = (%v, %v, %d, %v, %v)", md5Sum, sha1Sum, size, complete, err)
	}
}
