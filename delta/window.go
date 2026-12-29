package delta

import (
	"fmt"
	"math"

	"github.com/otuschhoff/go-svn/svn"
)

// OpKind identifies the source of bytes produced by an operation.
type OpKind uint8

// Operation kinds use the two-bit selectors from the svndiff wire format.
const (
	OpSource OpKind = iota
	OpTarget
	OpNew
)

// Op copies Length bytes from Offset in the source view, target view, or
// window NewData, according to Kind.
type Op struct {
	Kind   OpKind
	Offset int
	Length int
}

// Window transforms a source view into one target view.
type Window struct {
	SourceOffset int64
	SourceLength int
	TargetLength int
	Ops          []Op
	NewData      []byte
}

// ApplyWindow applies one delta window to its already-selected source view.
func ApplyWindow(source []byte, window Window) ([]byte, error) {
	return ApplyWindowInto(nil, source, window)
}

// ApplyWindowInto applies one delta window into dst (reusing dst's backing
// array when cap(dst) >= window.TargetLength) and returns the populated slice.
// Callers must ensure dst does not alias source or window.NewData.
func ApplyWindowInto(dst, source []byte, window Window) ([]byte, error) {
	if err := window.Validate(); err != nil {
		return nil, err
	}
	if len(source) != window.SourceLength {
		return nil, invalidOps("source view length is %d, want %d", len(source), window.SourceLength)
	}

	target := dst[:0]
	if cap(target) < window.TargetLength {
		target = make([]byte, 0, window.TargetLength)
	}
	for _, operation := range window.Ops {
		switch operation.Kind {
		case OpSource:
			target = append(target, source[operation.Offset:operation.Offset+operation.Length]...)
		case OpTarget:
			if operation.Offset+operation.Length <= len(target) {
				target = append(target, target[operation.Offset:operation.Offset+operation.Length]...)
			} else {
				// Overlapping target copy repeats the already-produced period
				// (libsvn_delta/text_delta.c:patterning_copy). cap(target) >=
				// TargetLength is guaranteed above and Validate() verified bounds.
				start := len(target)
				target = target[:start+operation.Length]
				period := copy(target[start:], target[operation.Offset:start])
				for copied := period; copied < operation.Length; copied *= 2 {
					copy(target[start+copied:], target[start:start+copied])
				}
			}
		case OpNew:
			target = append(target, window.NewData[operation.Offset:operation.Offset+operation.Length]...)
		}
	}
	return target, nil
}

// Validate checks structural bounds and verifies that the operations produce
// exactly TargetLength bytes. Wire decoders and appliers (SvndiffReader, Apply,
// diffFile, txnWindowHandler) additionally enforce MaxWindowSize on untrusted
// windows, whereas in-process Encoder callers may write larger synthetic windows.
func (window Window) Validate() error {
	if window.SourceOffset < 0 || window.SourceLength < 0 || window.TargetLength < 0 {
		return svn.NewError(svn.ErrSvndiffInvalidOps, "negative window offset or length")
	}
	if window.SourceOffset > math.MaxInt64-int64(window.SourceLength) {
		return svn.NewError(svn.ErrSvndiffInvalidOps, "source view offset and length overflow int64")
	}
	produced := 0
	for index, operation := range window.Ops {
		if err := window.validateOp(index, operation, produced); err != nil {
			return err
		}
		produced += operation.Length
	}
	if produced != window.TargetLength {
		return invalidOps("operations produce %d bytes, want %d", produced, window.TargetLength)
	}
	return nil
}

func (window *Window) validateOp(index int, operation Op, produced int) error {
	if operation.Offset < 0 || operation.Length <= 0 {
		return invalidOps("operation %d has invalid offset or length", index)
	}
	if operation.Length > window.TargetLength-produced {
		return invalidOps("operation %d exceeds target length", index)
	}
	switch operation.Kind {
	case OpSource:
		if operation.Offset > window.SourceLength-operation.Length {
			return invalidOps("source operation %d exceeds source view", index)
		}
	case OpTarget:
		if operation.Offset >= produced {
			return invalidOps("target operation %d starts beyond produced data", index)
		}
	case OpNew:
		if operation.Offset > len(window.NewData)-operation.Length {
			return invalidOps("new-data operation %d exceeds new data", index)
		}
	default:
		return invalidOps("operation %d has unknown kind %d", index, operation.Kind)
	}
	return nil
}

func invalidOps(format string, args ...any) error {
	return svn.NewError(svn.ErrSvndiffInvalidOps, fmt.Sprintf(format, args...))
}
