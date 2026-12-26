package ra

import (
	"errors"
	"net"
	"runtime"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	// APR_OS_START_SYSERR and APR_OS_START_EAIERR from apr_errno.h.
	aprOSStartSysErr = 720000
	aprOSStartEAIErr = 670000
	eaiNonameLinux   = 2
	eaiNonameBSD     = 8
	wsaHostNotFound  = 11001
)

// DialError gives a failed connection the code that APR reports for it, with message, or with unknownHost when the name
// does not resolve. Other errors yield nil.
func DialError(err error, message, unknownHost string) error {
	if dns, ok := errors.AsType[*net.DNSError](err); ok && dns.IsNotFound {
		code := aprOSStartEAIErr + eaiNonameLinux
		switch runtime.GOOS {
		case "windows":
			code = aprOSStartSysErr + wsaHostNotFound
		case "darwin", "freebsd", "netbsd", "openbsd":
			code = aprOSStartEAIErr + eaiNonameBSD
		}
		return svn.Wrap(svn.Code(code), unknownHost, err)
	}
	return svnio.WrapErrno(err, message)
}
