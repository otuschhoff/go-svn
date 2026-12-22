package svn

import (
	"errors"
	"fmt"
)

//go:generate go run ./internal/generrors -header ../testdata/svn_error_codes.h -output errors_codes.go

// Code is an APR or Subversion error number that can serve as an errors.Is target.
type Code int32

// Well-known APR/Subversion error codes not present in the generated table.
const (
	ErrAPRNoEnt                 Code = 2      // APR_ENOENT (POSIX ENOENT)
	ErrAPRExist                 Code = 17     // APR_EEXIST (POSIX EEXIST)
	ErrWCDifferentStorePristine Code = 155042 // SVN_ERR_WC_INCOMPATIBLE_SETTINGS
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

// DefaultMessage returns the standard message for code or its symbolic name if unknown.
func (code Code) DefaultMessage() string { return code.Error() }

// Error associates a Subversion code and optional message with an underlying error.
type Error struct {
	Code    Code
	Message string
	Child   error
}

// NewError constructs an error that uses the default code message if message is empty.
func NewError(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Wrap adds a Subversion code and message to child, returning nil if child is nil.
func Wrap(code Code, message string, child error) error {
	if child == nil {
		return nil
	}
	return &Error{Code: code, Message: message, Child: child}
}

// Trace wraps err with the code of the first *Error in its chain.
// It returns err unchanged if there is no such error.
func Trace(err error) error {
	if err == nil {
		return nil
	}
	var svnError *Error
	if errors.As(err, &svnError) {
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

// Is matches a Code or another *Error by code alone.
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

// ErrorCode returns the first *Error code in err, falling back to a bare Code.
func ErrorCode(err error) (Code, bool) {
	var svnError *Error
	if errors.As(err, &svnError) {
		return svnError.Code, true
	}
	var code Code
	if errors.As(err, &code) {
		return code, true
	}
	return 0, false
}
