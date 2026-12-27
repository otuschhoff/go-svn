package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/otuschhoff/go-svn/server/dav"
)

const (
	modeAnonymous           = "anonymous"
	modeMixed               = "mixed"
	modeNoAuthWhenAnonymous = "no-auth-when-anonymous"
	modeUser                = "user"
	modeAnonymousOff        = "anonymous-off"
	modeGroup               = "group"
	modeAny                 = "any"
	modeAll                 = "all"
	modePlain               = "plain"

	htmlLatin1ContentType = "text/html; charset=iso-8859-1"
	unauthorizedHTMLHead  = "<!DOCTYPE HTML PUBLIC \"-//W3C//DTD HTML 4.01//EN\" \"http://www.w3.org/TR/html4/strict.dtd\">\n" +
		"<html><head>\n<title>401 Unauthorized</title>\n</head><body>\n" +
		"<h1>Unauthorized</h1>\n" +
		"<p>This server could not verify that you\n" +
		"are authorized to access the document\n" +
		"requested.  Either you supplied the wrong\n" +
		"credentials (e.g., bad password), or your\n" +
		"browser doesn't understand how to supply\n" +
		"the credentials required.</p>\n"
	unauthorizedHTMLTailSig   = "<hr>\n</body></html>\n"
	unauthorizedHTMLTailNoSig = "</body></html>\n"
)

// isAnonymousReadMethod matches Apache Subversion davautocheck.sh:605-609
// (<LimitExcept GET PROPFIND OPTIONS REPORT>, where Apache's GET limit also
// covers HEAD), requiring authentication on MOVE and all mutating/unknown
// HTTP/WebDAV methods.
func isAnonymousReadMethod(method string) bool {
	if dav.IsWriteMethod(method) {
		return false
	}
	switch method {
	case http.MethodGet, http.MethodHead, "PROPFIND", http.MethodOptions, "REPORT":
		return true
	default:
		return false
	}
}

// isValidBasicUsername rejects empty usernames (which Subversion interprets as
// $anonymous / empty svn:author) and RFC 7617 Section 2 control characters.
func isValidBasicUsername(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		if name[i] < ' ' || name[i] == 0x7f {
			return false
		}
	}
	return true
}

func wrapSafeVerifier(verify func(string, string) bool) func(string, string) bool {
	if verify == nil {
		return nil
	}
	return func(name, password string) bool {
		if !isValidBasicUsername(name) {
			return false
		}
		return verify(name, password)
	}
}

func singleBasicAuth(r *http.Request, authHeaders []string) (string, string, bool) {
	if r == nil || len(authHeaders) != 1 || authHeaders[0] == "" {
		return "", "", false
	}
	name, password, ok := r.BasicAuth()
	if !ok || !isValidBasicUsername(name) {
		return "", "", false
	}
	return name, password, true
}

func authenticatedBasicUser(r *http.Request) string {
	if r == nil {
		return ""
	}
	name, _, ok := singleBasicAuth(r, r.Header.Values("Authorization"))
	if !ok {
		return ""
	}
	return name
}

func sendUnauthorizedHTML(w http.ResponseWriter, method string, hideSignature bool) {
	if w == nil {
		return
	}
	w.Header().Set("Content-Type", htmlLatin1ContentType)
	w.Header().Set("WWW-Authenticate", realm)
	w.WriteHeader(http.StatusUnauthorized)
	if method == http.MethodHead {
		return
	}
	tail := unauthorizedHTMLTailSig
	if hideSignature {
		tail = unauthorizedHTMLTailNoSig
	}
	_, _ = io.WriteString(w, unauthorizedHTMLHead+tail)
}

// unauthorizedBodyAdapter sits beneath challenge so that when an anonymous
// read-only request is denied by authz (403 -> 401 via challenge), the wire
// response carries a matching 401 Unauthorized HTML body instead of a stale
// 403 Forbidden HTML body, suppresses bodies on HEAD, and ignores duplicate
// WriteHeader calls.
type unauthorizedBodyAdapter struct {
	http.ResponseWriter
	method        string
	hideSignature bool
	wroteHeader   bool
	rewrote401    bool
}

func (a *unauthorizedBodyAdapter) Unwrap() http.ResponseWriter {
	return a.ResponseWriter
}

func (a *unauthorizedBodyAdapter) WriteHeader(code int) {
	if a.wroteHeader {
		return
	}
	a.wroteHeader = true
	if code == http.StatusUnauthorized {
		a.rewrote401 = true
		a.Header().Set("Content-Type", htmlLatin1ContentType)
		a.ResponseWriter.WriteHeader(http.StatusUnauthorized)
		if a.method != http.MethodHead {
			tail := unauthorizedHTMLTailSig
			if a.hideSignature {
				tail = unauthorizedHTMLTailNoSig
			}
			_, _ = io.WriteString(a.ResponseWriter, unauthorizedHTMLHead+tail)
		}
		return
	}
	a.ResponseWriter.WriteHeader(code)
}

func (a *unauthorizedBodyAdapter) Write(p []byte) (int, error) {
	if !a.wroteHeader {
		a.wroteHeader = true
	}
	if a.rewrote401 {
		return len(p), nil
	}
	n, err := a.ResponseWriter.Write(p)
	if err != nil {
		return n, fmt.Errorf("write response: %w", err)
	}
	return n, nil
}

// isHTTPTokenChar reports whether b is an RFC 9110 Section 5.1 tchar.
func isHTTPTokenChar(b byte) bool {
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

func validateHeaderRequirement(header, value string) error {
	if header == "" || value == "" {
		return errors.New("missing required header or value")
	}
	for i := range len(header) {
		if !isHTTPTokenChar(header[i]) {
			return fmt.Errorf("invalid HTTP header name %q", header)
		}
	}
	for i := range len(value) {
		b := value[i]
		if (b < ' ' && b != '\t') || b == 0x7f {
			return errors.New("invalid control character in required header value")
		}
	}
	return nil
}
