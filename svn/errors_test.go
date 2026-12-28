package svn

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"testing"
)

func TestKnownErrorCodes(t *testing.T) {
	tests := map[Code]int32{
		ErrFSNotFound:      160013,
		ErrRANotAuthorized: 170001,
		ErrWCLocked:        155004,
		ErrFSTxnOutOfDate:  160028,
		ErrRASvnUnknownCmd: 210001,
	}
	for code, want := range tests {
		if int32(code) != want {
			t.Errorf("%s = %d, want %d", code, code, want)
		}
	}
	if len(errorDefinitions) < 300 {
		t.Fatalf("generated error table has %d entries", len(errorDefinitions))
	}
}

func TestErrorMatchingByCode(t *testing.T) {
	root := NewError(ErrFSNotFound, "missing trunk")
	err := Wrap(ErrRASvnCmdErr, "server command failed", root)
	if !errors.Is(err, ErrFSNotFound) || !errors.Is(err, ErrRASvnCmdErr) {
		t.Fatalf("errors.Is did not traverse SVN code chain: %v", err)
	}
	if errors.Is(err, ErrWCLocked) {
		t.Fatal("errors.Is matched unrelated code")
	}
	if code, ok := ErrorCode(fmt.Errorf("context: %w", root)); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode() = %v, %v", code, ok)
	}
}

func TestTracePreservesCode(t *testing.T) {
	err := Trace(NewError(ErrFSNotFound, "specific message"))
	if !errors.Is(err, ErrFSNotFound) {
		t.Fatalf("Trace lost code: %v", err)
	}
	if got := err.Error(); got != ErrFSNotFound.DefaultMessage() {
		t.Fatalf("Trace error = %q, want default %q", got, ErrFSNotFound.DefaultMessage())
	}

	// Bare Tier-1 Code sentinels must also be wrapped by Trace.
	bareTraced := Trace(ErrFSNotFound)
	if !errors.Is(bareTraced, ErrFSNotFound) || bareTraced.Error() != ErrFSNotFound.DefaultMessage() {
		t.Fatalf("Trace(bare Code) = %#v (%q), want %q", bareTraced, bareTraced, ErrFSNotFound.DefaultMessage())
	}
}

type customNilPtrErr struct{}

func (*customNilPtrErr) Error() string { return "custom" }

type cyclicWrapperErr struct {
	next error
}

func (*cyclicWrapperErr) Error() string   { return "cycle" }
func (e *cyclicWrapperErr) Unwrap() error { return e.next }

type branchingCycleErr struct {
	children []error
}

func (*branchingCycleErr) Error() string     { return "branch-cycle" }
func (e *branchingCycleErr) Unwrap() []error { return e.children }

type sliceBranchCycleErr []error

func (sliceBranchCycleErr) Error() string     { return "slice-branch-cycle" }
func (e sliceBranchCycleErr) Unwrap() []error { return e }

type nonComparableWrapperErr struct {
	tags  []string
	child error
}

func (nonComparableWrapperErr) Error() string   { return "non-comparable" }
func (e nonComparableWrapperErr) Unwrap() error { return e.child }

type structBranchCycleErr struct {
	children []error
}

func (structBranchCycleErr) Error() string     { return "struct-branch-cycle" }
func (e structBranchCycleErr) Unwrap() []error { return []error{e, e} }

type nanBranchCycleErr struct {
	v float64
}

func (nanBranchCycleErr) Error() string     { return "nan-branch-cycle" }
func (e nanBranchCycleErr) Unwrap() []error { return []error{e, e} }

type nonComparableMultiErr struct {
	children []error
}

func (nonComparableMultiErr) Error() string     { return "non-comparable-multi" }
func (e nonComparableMultiErr) Unwrap() []error { return e.children }

type closureWrapErr func() error

func (closureWrapErr) Error() string   { return "closure-wrap" }
func (f closureWrapErr) Unwrap() error { return f() }

type closureMultiErr func() []error

func (closureMultiErr) Error() string     { return "closure-multi" }
func (f closureMultiErr) Unwrap() []error { return f() }

func makeClosureWrap(child error) closureWrapErr {
	return func() error { return child }
}

func TestTypedNilAndCyclicErrorSafety(t *testing.T) {
	t.Parallel()
	var typedNilSVN *Error
	var errSVN error = typedNilSVN
	if code, ok := ErrorCode(errSVN); ok || code != 0 {
		t.Fatalf("ErrorCode(typed-nil *Error) = (%v, %v), want (0, false)", code, ok)
	}
	if got := Trace(errSVN); got != nil {
		t.Fatalf("Trace(typed-nil *Error) = %#v, want nil", got)
	}
	if got := Wrap(ErrFSGeneral, "ctx", errSVN); got != nil {
		t.Fatalf("Wrap(typed-nil *Error) = %#v, want nil", got)
	}

	var typedNilCustom *customNilPtrErr
	var errCustom error = typedNilCustom
	if got := Wrap(ErrFSGeneral, "ctx", errCustom); got != nil {
		t.Fatalf("Wrap(typed-nil custom error) = %#v, want nil", got)
	}
	if got := Trace(errCustom); got != nil {
		t.Fatalf("Trace(typed-nil custom error) = %#v, want nil", got)
	}

	// Joined error where a typed-nil *Error precedes a valid *Error must still resolve the valid code.
	joined := errors.Join(errSVN, NewError(ErrWCLocked, "locked"))
	if code, ok := ErrorCode(joined); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(Join(typed-nil, ErrWCLocked)) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}

	// Depth-first, left-to-right order: wrapped ErrFSNotFound before sibling ErrWCLocked
	// must select ErrFSNotFound even when preceded by a typed-nil *Error.
	dfsOrdered := errors.Join(errSVN, fmt.Errorf("context: %w", NewError(ErrFSNotFound, "")), NewError(ErrWCLocked, ""))
	if code, ok := ErrorCode(dfsOrdered); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode(DFS left-to-right) = (%v, %v), want (ErrFSNotFound, true)", code, ok)
	}

	// Wide join (> maxErrorChainDepth siblings) must still reach valid trailing errors.
	wideChildren := make([]error, maxErrorChainDepth+10)
	for i := range maxErrorChainDepth + 9 {
		wideChildren[i] = errSVN
	}
	wideChildren[len(wideChildren)-1] = NewError(ErrWCLocked, "late sibling")
	if code, ok := ErrorCode(errors.Join(wideChildren...)); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(wide join) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}

	// Typed-nil *url.Error inside a join (whose Unwrap dereferences its receiver)
	// must not panic during either *Error or bare-Code search, or in Trace.
	var typedNilURL *url.Error
	joinWithNilURL := errors.Join(typedNilURL, NewError(ErrWCLocked, "locked"))
	if code, ok := ErrorCode(joinWithNilURL); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(Join(nil *url.Error, *Error)) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(joinWithNilURL); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(Join(nil *url.Error, *Error)) = %v, want ErrWCLocked", traced)
	}
	joinWithNilURLBare := errors.Join(typedNilURL, ErrFSNotFound)
	if code, ok := ErrorCode(joinWithNilURLBare); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode(Join(nil *url.Error, bare Code)) = (%v, %v), want (ErrFSNotFound, true)", code, ok)
	}
	if traced := Trace(joinWithNilURLBare); !errors.Is(traced, ErrFSNotFound) {
		t.Fatalf("Trace(Join(nil *url.Error, bare Code)) = %v, want ErrFSNotFound", traced)
	}

	// Cyclic error wrappers terminate cleanly without stack overflow.
	cyc := &cyclicWrapperErr{}
	cyc.next = cyc
	if code, ok := ErrorCode(cyc); ok || code != 0 {
		t.Fatalf("ErrorCode(cyclic wrapper) = (%v, %v), want (0, false)", code, ok)
	}

	// Branching cycle (Unwrap() []error returning [self, self]) before a valid
	// sibling must finish immediately without exponential blowup, in both ErrorCode and Trace.
	branch := &branchingCycleErr{}
	branch.children = []error{branch, branch}
	branchJoined := errors.Join(branch, NewError(ErrWCLocked, "after-cycle"))
	if code, ok := ErrorCode(branchJoined); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(branching cycle + ErrWCLocked) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(branchJoined); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(branching cycle + ErrWCLocked) = %v, want ErrWCLocked", traced)
	}

	// Non-comparable slice branching cycle and non-comparable struct wrappers must
	// neither panic nor hang.
	sliceCyc := make(sliceBranchCycleErr, 2)
	sliceCyc[0] = sliceCyc
	sliceCyc[1] = sliceCyc
	if code, ok := ErrorCode(errors.Join(sliceCyc, NewError(ErrFSNotFound, "after-slice-cycle"))); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode(slice branching cycle + ErrFSNotFound) = (%v, %v), want (ErrFSNotFound, true)", code, ok)
	}
	nonComp := nonComparableWrapperErr{tags: []string{"a", "b"}, child: NewError(ErrFSNotFound, "wrapped")}
	if code, ok := ErrorCode(errors.Join(nonComp, NewError(ErrWCLocked, "second"))); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode(non-comparable struct wrapper) = (%v, %v), want (ErrFSNotFound, true)", code, ok)
	}

	// Non-comparable value-receiver struct cycle returning [e, e] before a valid
	// sibling must terminate quickly without dropping the sibling in ErrorCode or Trace.
	structCycle := structBranchCycleErr{children: make([]error, 1)}
	structCycleJoined := errors.Join(structCycle, NewError(ErrWCLocked, "after-struct-cycle"))
	if code, ok := ErrorCode(structCycleJoined); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(struct branching cycle + ErrWCLocked) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(structCycleJoined); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(struct branching cycle + ErrWCLocked) = %v, want ErrWCLocked", traced)
	}

	// Comparable error containing NaN (err != err) returning [e, e] must not
	// bypass cycle detection and stall ErrorCode or Trace.
	nanCycleJoined := errors.Join(nanBranchCycleErr{v: math.NaN()}, NewError(ErrWCLocked, "after-nan-cycle"))
	if code, ok := ErrorCode(nanCycleJoined); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(NaN branching cycle + ErrWCLocked) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(nanCycleJoined); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(NaN branching cycle + ErrWCLocked) = %v, want ErrWCLocked", traced)
	}

	// Wide join of 260 distinct non-comparable wrappers wrapped inside another
	// non-comparable ancestor must still reach the valid trailing sibling.
	const wideCount = 260
	wideNonComp := make([]error, wideCount)
	for i := range wideCount - 1 {
		wideNonComp[i] = nonComparableWrapperErr{tags: []string{"x"}}
	}
	wideNonComp[len(wideNonComp)-1] = nonComparableWrapperErr{tags: []string{"last"}, child: NewError(ErrWCLocked, "late-noncomp-sibling")}
	wrappedWide := nonComparableWrapperErr{tags: []string{"outer"}, child: errors.Join(wideNonComp...)}
	if code, ok := ErrorCode(wrappedWide); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(wrapped wide non-comparable join) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(wrappedWide); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(wrapped wide non-comparable join) = %v, want ErrWCLocked", traced)
	}

	// Distinct acyclic same-type nesting (three nested nonComparableWrapperErr
	// and two nested nonComparableMultiErr) before a later sibling must not be
	// falsely pruned as a cycle in either ErrorCode or Trace.
	nestedSingle := nonComparableWrapperErr{
		tags: []string{"1"},
		child: nonComparableWrapperErr{
			tags: []string{"2"},
			child: nonComparableWrapperErr{
				tags:  []string{"3"},
				child: NewError(ErrFSNotFound, "deep-acyclic"),
			},
		},
	}
	nestedSingleJoined := errors.Join(nestedSingle, NewError(ErrWCLocked, "second"))
	if code, ok := ErrorCode(nestedSingleJoined); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode(3x nested non-comparable wrappers) = (%v, %v), want (ErrFSNotFound, true)", code, ok)
	}
	if traced := Trace(nestedSingleJoined); !errors.Is(traced, ErrFSNotFound) {
		t.Fatalf("Trace(3x nested non-comparable wrappers) = %v, want ErrFSNotFound", traced)
	}
	nestedMulti := nonComparableMultiErr{
		children: []error{
			nonComparableMultiErr{children: []error{NewError(ErrFSNotFound, "nested-multi")}},
		},
	}
	nestedMultiJoined := errors.Join(nestedMulti, NewError(ErrWCLocked, "second"))
	if code, ok := ErrorCode(nestedMultiJoined); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode(2x nested non-comparable multi-errors) = (%v, %v), want (ErrFSNotFound, true)", code, ok)
	}
	if traced := Trace(nestedMultiJoined); !errors.Is(traced, ErrFSNotFound) {
		t.Fatalf("Trace(2x nested non-comparable multi-errors) = %v, want ErrFSNotFound", traced)
	}

	// Distinct closures created at the same call site share a function code pointer
	// but capture different children; nesting them must not conflate them as a cycle.
	nestedClosures := errors.Join(
		makeClosureWrap(makeClosureWrap(NewError(ErrFSNotFound, "from-closure"))),
		NewError(ErrWCLocked, "later-sibling"),
	)
	if code, ok := ErrorCode(nestedClosures); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode(nested closures) = (%v, %v), want (ErrFSNotFound, true)", code, ok)
	}
	if traced := Trace(nestedClosures); !errors.Is(traced, ErrFSNotFound) {
		t.Fatalf("Trace(nested closures) = %v, want ErrFSNotFound", traced)
	}

	// Branching closure cycle still terminates cleanly and reaches trailing sibling.
	var cyclicClosure closureMultiErr
	cyclicClosure = func() []error { return []error{cyclicClosure, cyclicClosure} }
	cyclicClosureJoined := errors.Join(cyclicClosure, NewError(ErrWCLocked, "after-closure-cycle"))
	if code, ok := ErrorCode(cyclicClosureJoined); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(closure branching cycle) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(cyclicClosureJoined); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(closure branching cycle) = %v, want ErrWCLocked", traced)
	}

	// Wide closure children (260 distinct closureWrapErr siblings) beneath a
	// closure-valued multi-error ancestor must not exhaust a shared budget and
	// hide the trailing sibling.
	wideClosures := make([]error, wideCount)
	for i := range wideCount - 1 {
		wideClosures[i] = makeClosureWrap(errors.New("plain"))
	}
	wideClosures[len(wideClosures)-1] = makeClosureWrap(NewError(ErrWCLocked, "late-closure-sibling"))
	wideClosureAncestor := closureMultiErr(func() []error { return wideClosures })
	if code, ok := ErrorCode(wideClosureAncestor); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(closureMultiErr with 260 closureWrapErr children) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(wideClosureAncestor); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(closureMultiErr with 260 closureWrapErr children) = %v, want ErrWCLocked", traced)
	}

	// A closure-valued ancestor containing a cyclic closure child followed by a
	// valid closure sibling must terminate cleanly and still reach the sibling.
	cyclicUnderClosure := closureMultiErr(func() []error {
		return []error{cyclicClosure, makeClosureWrap(NewError(ErrWCLocked, "after-cyclic-child"))}
	})
	if code, ok := ErrorCode(cyclicUnderClosure); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(closureMultiErr with cyclic + valid child) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(cyclicUnderClosure); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(closureMultiErr with cyclic + valid child) = %v, want ErrWCLocked", traced)
	}

	// Same cases nested inside a keyable errors.Join or closureWrapErr ancestor.
	nestedWideClosure := errors.Join(errors.New("first"), wideClosureAncestor)
	if code, ok := ErrorCode(nestedWideClosure); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(Join(plain, wideClosureAncestor)) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	wrappedWideJoin := makeClosureWrap(errors.Join(wideClosures...))
	if code, ok := ErrorCode(wrappedWideJoin); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(closureWrap(Join(260 closures))) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}

	// Closure returning a fresh errors.Join cycle on every Unwrap() call must
	// still terminate cleanly and reach a trailing sibling.
	var freshJoinCycle closureWrapErr
	freshJoinCycle = func() error { return errors.Join(freshJoinCycle, freshJoinCycle) }
	freshJoinCycleJoined := errors.Join(freshJoinCycle, NewError(ErrWCLocked, "after-fresh-join-cycle"))
	if code, ok := ErrorCode(freshJoinCycleJoined); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(fresh-join closure cycle) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(freshJoinCycleJoined); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(fresh-join closure cycle) = %v, want ErrWCLocked", traced)
	}

	// 40-level diamond DAG of non-comparable multi-errors (2^40 paths without
	// memoization) before a valid trailing sibling must finish in microseconds.
	dag := errors.New("leaf")
	for range 40 {
		dag = nonComparableMultiErr{children: []error{dag, dag}}
	}
	dagJoined := errors.Join(dag, NewError(ErrWCLocked, "after-40-level-dag"))
	if code, ok := ErrorCode(dagJoined); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(40-level non-comparable DAG) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}
	if traced := Trace(dagJoined); !errors.Is(traced, ErrWCLocked) {
		t.Fatalf("Trace(40-level non-comparable DAG) = %v, want ErrWCLocked", traced)
	}

	// Subslices sharing a backing-array start but having different lengths must
	// not collide in visited-node deduplication.
	sharedBacking := sliceBranchCycleErr{errors.New("plain"), NewError(ErrWCLocked, "second")}
	if code, ok := ErrorCode(errors.Join(sharedBacking[:1], sharedBacking)); !ok || code != ErrWCLocked {
		t.Fatalf("ErrorCode(Join(b[:1], b)) = (%v, %v), want (ErrWCLocked, true)", code, ok)
	}

	// A shared node first encountered at depth maxErrorChainDepth-1 (so its child
	// is truncated by the depth limit) must still be explored when reached again
	// at a shallower depth.
	shared := fmt.Errorf("shared: %w", NewError(ErrFSNotFound, "shallow-retry"))
	deep := shared
	for range maxErrorChainDepth - 2 {
		deep = fmt.Errorf("layer: %w", deep)
	}
	deepThenShallow := errors.Join(deep, shared)
	if code, ok := ErrorCode(deepThenShallow); !ok || code != ErrFSNotFound {
		t.Fatalf("ErrorCode(Join(deep, shared)) = (%v, %v), want (ErrFSNotFound, true)", code, ok)
	}
	if traced := Trace(deepThenShallow); !errors.Is(traced, ErrFSNotFound) {
		t.Fatalf("Trace(Join(deep, shared)) = %v, want ErrFSNotFound", traced)
	}

	// Nil receiver helpers.
	if typedNilSVN.Error() != "<nil>" || typedNilSVN.Unwrap() != nil || typedNilSVN.Is(ErrFSNotFound) {
		t.Fatal("nil *Error methods misbehaved")
	}

	// Unknown Code formatting without fmt.Sprintf.
	if got := Code(999999).String(); got != "SVN_ERR_999999" {
		t.Fatalf("Code(999999).String() = %q, want SVN_ERR_999999", got)
	}

	// ParseNodeKind, ParseDepth, and Tristate round-trip & unknown formatting.
	for _, nk := range []NodeKind{NodeNone, NodeFile, NodeDir, NodeUnknown, NodeSymlink} {
		parsed, err := ParseNodeKind(nk.String())
		if err != nil || parsed != nk {
			t.Fatalf("ParseNodeKind(%q) = (%v, %v), want (%v, nil)", nk.String(), parsed, err, nk)
		}
	}
	if _, err := ParseNodeKind("bogus"); err == nil {
		t.Fatal("ParseNodeKind(bogus) succeeded unexpectedly")
	}
	if got := NodeKind(99).String(); got != "NodeKind(99)" {
		t.Fatalf("NodeKind(99).String() = %q, want NodeKind(99)", got)
	}
	if got := Depth(99).String(); got != "Depth(99)" {
		t.Fatalf("Depth(99).String() = %q, want Depth(99)", got)
	}
	if TristateTrue.String() != "true" || TristateFalse.String() != "false" || TristateUnknown.String() != "unknown" || Tristate(99).String() != "unknown" {
		t.Fatal("Tristate.String() mismatch")
	}
}
