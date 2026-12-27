package svn

import (
	"errors"
	"fmt"
)

//go:generate go run ./internal/generrors -header ../testdata/svn_error_codes.h -output errors_codes.go

// Code is an Apache Subversion or APR error number. It is itself an error, so a bare
// Code can be returned and matched with errors.Is.
type Code int32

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
	return fmt.Sprintf("SVN_ERR_%d", code)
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

// NewError returns an Error without a cause. An empty message selects the default for code.
func NewError(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Wrap returns an Error caused by child, or nil when child is nil.
func Wrap(code Code, message string, child error) error {
	if child == nil {
		return nil
	}
	return &Error{Code: code, Message: message, Child: child}
}

// Trace adds an Error with the code of the first *Error in the chain of err and its default
// message. Errors without one are returned unchanged.
func Trace(err error) error {
	if err == nil {
		return nil
	}
	if svnError, ok := errors.AsType[*Error](err); ok {
		return &Error{Code: svnError.Code, Child: err}
	}
	return err
}

func (err *Error) Error() string {
	if err == nil {
		return "<nil>"
	}
	message := err.Message
	if message == "" {
		message = err.Code.DefaultMessage()
	}
	if message == "" && err.Child != nil {
		return err.Child.Error()
	}
	return message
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

// ErrorCode returns the code of the first *Error in the chain of err, or else of the first
// bare Code. The result is false when there is neither.
func ErrorCode(err error) (Code, bool) {
	if svnError, ok := errors.AsType[*Error](err); ok {
		return svnError.Code, true
	}
	if code, ok := errors.AsType[Code](err); ok {
		return code, true
	}
	return 0, false
}
