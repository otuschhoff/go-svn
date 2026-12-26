package svnio

import (
	"errors"
	"runtime"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/svn"
)

// aprOSStartSysErr is APR_OS_START_SYSERR from apr_errno.h.
const aprOSStartSysErr = 720000

// WrapErrno reports a system error like svn_error_wrap_apr: with the code of APR and the system's text after message.
// Other errors yield nil.
func WrapErrno(err error, message string) error {
	errno, ok := errors.AsType[syscall.Errno](err)
	if !ok || errno == 0 {
		return nil
	}
	code, text := int(errno), errno.Error()
	if runtime.GOOS == "windows" {
		code += aprOSStartSysErr
	}
	if text != "" {
		message += ": " + strings.ToUpper(text[:1]) + text[1:]
	}
	return svn.Wrap(svn.Code(code), message, err) //nolint:gosec // system error numbers are small
}
