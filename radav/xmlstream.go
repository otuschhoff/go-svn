package radav

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

func responseError(response *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	code := statusCode(response.StatusCode)
	message := strings.TrimSpace(string(data))
	var parsed davxml.Error
	if xml.Unmarshal(data, &parsed) == nil && strings.TrimSpace(parsed.Human.Text) != "" {
		message = strings.TrimSpace(parsed.Human.Text)
		if number, err := strconv.ParseUint(parsed.Human.Code, 10, 32); err == nil {
			code = svn.Code(number)
		}
	}
	if message == "" {
		message = response.Status
	}
	return &svn.Error{Code: code, Message: message}
}

func statusCode(status int) svn.Code {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		// libsvn_ra_serf/util.c:795 (svn_ra_serf__error_on_status).
		return svn.ErrRADAVRelocated
	case http.StatusUnauthorized, http.StatusForbidden:
		return svn.ErrRANotAuthorized
	case http.StatusNotFound:
		// libsvn_ra_serf/util.c:1868; a DAV errcode still takes precedence.
		return svn.ErrFSNotFound
	case http.StatusPreconditionFailed:
		return svn.ErrRADAVPreconditionFailed
	case http.StatusMethodNotAllowed:
		return svn.ErrRADAVMethodNotAllowed
	default:
		return svn.ErrRADAVRequestFailed
	}
}

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", svn.ErrRADAVMalformedData, fmt.Sprintf(format, args...))
}
