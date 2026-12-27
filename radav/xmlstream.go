package radav

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const maxErrorResponseBytes = 1 << 20

func responseError(response *http.Response) error {
	if err := serverError(response); err != nil {
		return err
	}
	return statusError(response)
}

// serverError returns the error in a DAV error body, or nil. Other bodies, such as HTML pages, are ignored like in ra_serf.
func serverError(response *http.Response) *svn.Error {
	if response == nil || response.Body == nil {
		return nil
	}
	data, _ := io.ReadAll(io.LimitReader(response.Body, maxErrorResponseBytes))
	var parsed davxml.Error
	valid := xml.Unmarshal(data, &parsed) == nil
	message := strings.TrimSpace(parsed.Human.Text)
	if !valid || message == "" {
		return nil
	}
	code := statusError(response).Code
	if number, err := strconv.ParseUint(parsed.Human.Code, 10, 31); err == nil {
		code = svn.Code(number)
	}
	return &svn.Error{Code: code, Message: message}
}

// statusError follows svn_ra_serf__unexpected_status in libsvn_ra_serf/util.c.
func statusError(response *http.Response) *svn.Error {
	if response == nil {
		return &svn.Error{Code: svn.ErrRADAVRequestFailed, Message: "DAV request failed"}
	}
	method, target := "", ""
	if response.Request != nil {
		method = response.Request.Method
		if response.Request.URL != nil {
			target = svnpath.URIEncode(response.Request.URL.Path)
		}
	}
	reason := statusReason(response)
	code := svn.ErrRADAVRequestFailed
	var message string
	switch response.StatusCode {
	case http.StatusMovedPermanently:
		code, message = svn.ErrRADAVRelocated, fmt.Sprintf("Repository moved permanently to '%s'", sanitizeRelocationURL(response.Header.Get("Location")))
	case http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		code, message = svn.ErrRADAVRelocated, fmt.Sprintf("Repository moved temporarily to '%s'", sanitizeRelocationURL(response.Header.Get("Location")))
	case http.StatusCreated:
		message = fmt.Sprintf("Path '%s' unexpectedly created", target)
	case http.StatusNoContent:
		code, message = svn.ErrFSAlreadyExists, fmt.Sprintf("Path '%s' already exists", target)
	case http.StatusUnauthorized:
		code, message = svn.ErrRANotAuthorized, fmt.Sprintf("Unexpected HTTP status %d '%s' on '%s'", response.StatusCode, reason, target)
	case http.StatusForbidden:
		code, message = svn.ErrRADAVForbidden, fmt.Sprintf("Access to '%s' forbidden", target)
	case http.StatusNotFound:
		code, message = svn.ErrFSNotFound, fmt.Sprintf("'%s' path not found", target)
	case http.StatusMethodNotAllowed:
		code, message = svn.ErrRADAVMethodNotAllowed, fmt.Sprintf("The HTTP method '%s' is not allowed on '%s'", method, target)
	case http.StatusConflict:
		code, message = svn.ErrFSConflict, fmt.Sprintf("'%s' conflicts", target)
	case http.StatusLengthRequired:
		message = "DAV request failed: 411 Content length required. The server or an intermediate proxy does not accept chunked encoding."
	case http.StatusPreconditionFailed:
		code, message = svn.ErrRADAVPreconditionFailed, fmt.Sprintf("Precondition on '%s' failed", target)
	case http.StatusLocked:
		code, message = svn.ErrFSNoLockToken, fmt.Sprintf("'%s': no lock token available", target)
	case http.StatusInternalServerError:
		message = fmt.Sprintf("Unexpected server error %d '%s' on '%s'", response.StatusCode, reason, target)
	case http.StatusNotImplemented:
		code, message = svn.ErrUnsupportedFeature, fmt.Sprintf("The requested feature is not supported by '%s'", target)
	default:
		message = fmt.Sprintf("Unexpected HTTP status %d '%s' on '%s'", response.StatusCode, reason, target)
	}
	return &svn.Error{Code: code, Message: message}
}

// sanitizeRelocationURL redacts any embedded userinfo password and strips
// query, fragment, and control characters from an HTTP Location header before
// embedding it in an ErrRADAVRelocated diagnostic so OAuth/presigned query
// tokens or credentials in rejected redirects are never exposed.
func sanitizeRelocationURL(raw string) string {
	redacted := ra.RedactURL(strings.TrimSpace(raw))
	if idx := strings.IndexAny(redacted, "?#\r\n\x00"); idx >= 0 {
		redacted = redacted[:idx]
	}
	return redacted
}

func statusReason(response *http.Response) string {
	return strings.TrimSpace(strings.TrimPrefix(response.Status, strconv.Itoa(response.StatusCode)))
}

func malformed(format string, args ...any) error {
	return svn.NewError(svn.ErrRADAVMalformedData, fmt.Sprintf(format, args...))
}
