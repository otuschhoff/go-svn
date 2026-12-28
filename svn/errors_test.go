package svn

import (
	"errors"
	"fmt"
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
