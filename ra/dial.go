package ra

import (
	"errors"
	"net"
	"runtime"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/svn"
)

// DialError gives a failed connection the code that APR reports for it, with message, or with unknownHost when the name
// does not resolve. Other errors yield nil.
func DialError(err error, message, unknownHost string) error {
	// APR_OS_START_SYSERR and APR_OS_START_EAIERR.
	const windowsBase, resolverBase = 720000, 670000
	if dns, ok := errors.AsType[*net.DNSError](err); ok && dns.IsNotFound {
		code := resolverBase + 2 // EAI_NONAME of glibc
		switch runtime.GOOS {
		case "windows":
			code = windowsBase + 11001 // WSAHOST_NOT_FOUND
		case "darwin", "freebsd", "netbsd", "openbsd":
			code = resolverBase + 8
		}
		return svn.Wrap(svn.Code(code), unknownHost, err)
	}
	errno, ok := errors.AsType[syscall.Errno](err)
	if !ok || errno == 0 {
		return nil
	}
	code, text := int(errno), errno.Error()
	if runtime.GOOS == "windows" {
		code += windowsBase
	}
	return svn.Wrap(svn.Code(code), message+": "+strings.ToUpper(text[:1])+text[1:], err) //nolint:gosec // system error numbers are small
}
