package svn

import (
	"errors"
	"reflect"
	"strconv"
)

//go:generate go run ./internal/generrors -header ../testdata/svn_error_codes.h -output errors_codes.go

// Code is an Apache Subversion or APR error number. It is itself an error, so a bare
// Code can be returned and matched with errors.Is.
type Code int32

const (
	maxErrorChainDepth = 64
	errorDecimalBase   = 10
)

// Well-known APR/Subversion error codes not present in the generated table.
const (
	ErrAPRNoEnt                 Code = 2      // APR_ENOENT (POSIX ENOENT)
	ErrAPRExist                 Code = 17     // APR_EEXIST (POSIX EEXIST)
	ErrWCDifferentStorePristine Code = 155042 // SVN_ERR_WC_INCOMPATIBLE_SETTINGS

	// ErrExternalsProcessingMessage matches Apache Subversion's E205011 summary
	// message emitted when one or more externals fail during update/checkout/export.
	ErrExternalsProcessingMessage = "Failure occurred processing one or more externals definitions"
)

func (code Code) String() string {
	if definition, ok := errorDefinitions[code]; ok {
		return definition.name
	}
	return "SVN_ERR_" + strconv.FormatInt(int64(code), errorDecimalBase)
}

func (code Code) Error() string {
	if definition, ok := errorDefinitions[code]; ok {
		return definition.message
	}
	return code.String()
}

// DefaultMessage returns the message Subversion associates with code.
func (code Code) DefaultMessage() string { return code.Error() }

// Error is a Subversion error: a code, an optional message replacing the default one,
// and an optional cause.
type Error struct {
	Code    Code
	Message string
	Child   error
}

func isNilError(err error) bool {
	if err == nil {
		return true
	}
	switch e := any(err).(type) {
	case Code:
		return false
	case *Error:
		return e == nil
	default:
		switch rv := reflect.ValueOf(err); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can wrap a typed nil
		case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
			return rv.IsNil()
		default:
			return false
		}
	}
}

// NewError returns an Error without a cause. An empty message selects the default for code.
func NewError(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Wrap returns an Error caused by child, or nil when child is nil or a typed-nil error.
func Wrap(code Code, message string, child error) error {
	if isNilError(child) {
		return nil
	}
	return &Error{Code: code, Message: message, Child: child}
}

// Trace adds an Error with the code of the first *Error or bare Code in the chain of err
// and its default message. Nil/typed-nil errors return nil; errors without a Subversion
// code are returned unchanged.
func Trace(err error) error {
	if isNilError(err) {
		return nil
	}
	if code, ok := ErrorCode(err); ok {
		return &Error{Code: code, Child: err}
	}
	return err
}

func (err *Error) Error() string {
	if err == nil {
		return "<nil>"
	}
	current := err
	for range maxErrorChainDepth {
		if current.Message != "" {
			return current.Message
		}
		if def := current.Code.DefaultMessage(); def != "" {
			return def
		}
		if isNilError(current.Child) {
			return ""
		}
		next, ok := any(current.Child).(*Error)
		if !ok {
			return current.Child.Error()
		}
		if next == nil {
			return "<nil>"
		}
		current = next
	}
	return err.Code.String()
}

func (err *Error) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Child
}

// Is matches a Code or an *Error with the same code, regardless of message and cause.
func (err *Error) Is(target error) bool {
	if err == nil || target == nil {
		return false
	}
	switch target := target.(type) {
	case Code:
		return err.Code == target
	case *Error:
		return target != nil && err.Code == target.Code
	default:
		return false
	}
}

type errorDefinition struct {
	name    string
	message string
}

// ErrorCode returns the code of the first non-nil *Error in the chain of err, or else of
// the first bare Code. The result is false when there is neither.
func ErrorCode(err error) (Code, bool) {
	if isNilError(err) {
		return 0, false
	}
	if svnError, ok := errors.AsType[*Error](err); ok {
		if svnError != nil {
			return svnError.Code, true
		}
		if code, found := findNonNilErrorPtrCode(err); found {
			return code, true
		}
	}
	if code, ok := errors.AsType[Code](err); ok {
		return code, true
	}
	return 0, false
}

func findNonNilErrorPtrCode(root error) (Code, bool) {
	queue := [maxErrorChainDepth]error{root}
	head, tail := 0, 1
	for head < tail {
		cur := queue[head]
		head++
		if isNilError(cur) {
			continue
		}
		if se, ok := any(cur).(*Error); ok && se != nil {
			return se.Code, true
		}
		if single := errors.Unwrap(cur); single != nil {
			if tail < maxErrorChainDepth {
				queue[tail] = single
				tail++
			}
			continue
		}
		if multi, ok := any(cur).(interface{ Unwrap() []error }); ok {
			for _, child := range multi.Unwrap() {
				if tail >= maxErrorChainDepth {
					break
				}
				queue[tail] = child
				tail++
			}
		}
	}
	return 0, false
}
