// Package errctx records operation context without changing SVN diagnostics.
package errctx

import (
	"context"
	"fmt"
	"io"

	"github.com/otuschhoff/go-svn/svn"
)

type failure struct {
	op  string
	err error
}

// Wrap adds an operation to the diagnostic (%+v) form only. Error text is
// transmitted to SVN peers and printed verbatim by the command-line clients.
func Wrap(operation string, err error) error {
	// Callers also inspect concrete SVN codes and error chains directly.
	switch err.(type) { //nolint:errorlint // Only preserve bare SVN errors, not wrappers with their own context.
	case svn.Code, *svn.Error:
		return err
	}
	switch err { //nolint:errorlint // Only exact sentinels have an identity contract, not errors wrapping them.
	case nil, io.EOF, context.Canceled, context.DeadlineExceeded:
		return err
	default:
		return &failure{op: operation, err: err}
	}
}

func (e *failure) Error() string { return e.err.Error() }
func (e *failure) Unwrap() error { return e.err }

func (e *failure) Format(s fmt.State, verb rune) {
	if verb == 'v' && s.Flag('+') {
		fmt.Fprintf(s, "%s: %+v", e.op, e.err)
		return
	}
	fmt.Fprintf(s, fmt.FormatString(s, verb), e.err)
}
