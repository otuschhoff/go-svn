package dav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Handler serves exactly one of ParentPath and RootPath. Configure before use.
type Handler struct {
	ParentPath        string                     // SVNParentPath: the first URL component names a repository.
	RootPath          string                     // SVNPath: serve this repository directly.
	MountPath         string                     // Decoded URL prefix, e.g. /svn; empty for the server root.
	User              func(*http.Request) string // Authenticated identity supplied by middleware; nil means anonymous.
	AuthzFile         string                     // AuthzSVNAccessFile, reloaded for each request; empty allows all access.
	Access            *AccessPolicy              // Optional Basic policy, instead of User.
	ListParentPath    bool                       // Serve a collection of repositories at the parent URL.
	HideSignature     bool                       // ServerSignature Off.
	DenyRecursiveRoot bool                       // DontDoThat [recursive-actions] / = deny.
	IndexXSLT         string                     // SVNIndexXSLT stylesheet URI; empty serves HTML directory listings.
	DisableV2         bool                       // Advertise only HTTPv1 discovery resources.
	MaxRequestSize    int64                      // Maximum HTTP request body bytes; zero disables the limit.
	Cache             *fsfs.Cache                // Optional shared FSFS read cache across requests.
	RepCacheDriver    string                     // Optional database/sql driver name for FSFS rep-cache.db.
	Logger            *slog.Logger               // Optional diagnostics; requests and credentials are not logged.
}

const (
	xmlType                 = `text/xml; charset="utf-8"`
	htmlErrorType           = "text/html; charset=iso-8859-1"
	octetStreamType         = "application/octet-stream"
	declaration             = "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n"
	httpHeaderContentLength = "Content-Length"
	httpHeaderVary          = "Vary"
	httpHeaderAllow         = "Allow"
	httpEncodingAccept      = "Accept-Encoding"
	maxIfHeaderBytes        = 8190     // httpd.h LimitRequestFieldSize
	maxDAVXMLRequestBytes   = 16 << 20 // bound control/REPORT XML when MaxRequestSize is 0
)

type resource struct {
	kind, name, id string
	rev            svn.Revnum
}
type request struct {
	*ralocal.Session
	repository                       *repos.Repository
	rules                            *authz.Authz
	txn                              fs.Txn
	tree                             fs.TxnRoot
	ctx                              context.Context
	r                                *http.Request
	w                                http.ResponseWriter
	root, repo, uuid                 string
	indexXSLT, authzUser             string
	hideSignature, denyRecursiveRoot bool
	v2, started                      bool
	youngest                         svn.Revnum
	logger                           *slog.Logger
	resource
}

// Protocol errors have public messages; never send arbitrary filesystem errors.
type davError struct {
	status  int
	message string
}

func (e davError) Error() string { return e.message }

func escape(s string) string {
	clean := true
	for i := range len(s) {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '&' || c == '<' || c == '>' || c == '\'' || c == '"' {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
func uri(s string) string { return svnpath.URIEncode(s) }
func mappedType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ext == ".bin" {
		return "application/octet-stream"
	}
	typ, _, _ := strings.Cut(mime.TypeByExtension(ext), ";")
	return typ
}
func hasControl(s string) bool { return strings.IndexFunc(s, unicode.IsControl) >= 0 }

func valid(s string) bool {
	return utf8.ValidString(s) && !hasControl(s) && (s == "" || path.Clean(s) == s && s != "." && s != ".." && !strings.HasPrefix(s, "../"))
}

func revision(s string) (svn.Revnum, error) {
	n, e := strconv.ParseUint(s, 10, 63)
	if e != nil {
		return -1, svn.ErrIncorrectParams
	}
	return svn.Revnum(n), nil
}

// repos.c: parse the special URI space separately from public paths.
func parseResource(p, label string, head svn.Revnum) (resource, error) {
	a := resource{name: p, rev: head}
	if special, ok := strings.CutPrefix(p, "!svn/"); ok {
		var e error
		if a, e = parseSpecial(special, head); e != nil {
			return a, e
		}
	}
	if label != "" && a.kind == "vcc" {
		v, e := revision(label)
		if e != nil {
			return a, e
		}
		a.rev = v
		a.kind = "bln"
	}
	return a, nil
}

func parseSpecial(p string, head svn.Revnum) (resource, error) {
	a := resource{rev: head}
	var rest string
	a.kind, rest, _ = strings.Cut(p, "/")
	ok := false
	switch a.kind {
	case "vcc":
		ok = rest == "default"
	case "me":
		ok = rest == ""
	case "txn", "txr", "vtxn", "vtxr", "act", "wrk":
		a.id, a.name, _ = strings.Cut(rest, "/")
		ok = a.id != "" && (!a.stub() || a.name == "")
	case "wbl":
		var base string
		a.id, base, _ = strings.Cut(rest, "/")
		_, e := revision(base)
		ok = e == nil && a.id != ""
	case "rev", "bln", "rvr", "bc", "ver":
		n, name, _ := strings.Cut(rest, "/")
		v, e := revision(n)
		if e == nil {
			a.name, a.rev = name, v
		}
		ok = e == nil && (name == "" || a.kind != "rev" && a.kind != "bln")
	}
	if !ok {
		return a, svn.ErrFSNotFound
	}
	return a, nil
}

type httpError int

func (s httpError) Error() string { return http.StatusText(int(s)) }

// validRepoSegment uses regexp.MustCompile intentionally: CodeQL recognizes
// Regexp.MatchString as a taint barrier for repository names flowing from URL
// paths into repos.Open and repository hook execution (go/command-injection).
var validRepoSegment = regexp.MustCompile(`^[^\x00-\x1f\x7f/\\]+$`)

func htmlStatusDetail(status int, method, escapedExtra string) string {
	switch status {
	case http.StatusBadRequest:
		return "Your browser sent a request that this server could not understand.<br />\n" + escapedExtra
	case http.StatusUnauthorized:
		return "This server could not verify that you\nare authorized to access the document\nrequested.  Either you supplied the wrong\ncredentials (e.g., bad password), or your\nbrowser doesn't understand how to supply\nthe credentials required."
	case http.StatusForbidden:
		return "You don't have permission to access this resource."
	case http.StatusNotFound:
		return "The requested URL was not found on this server."
	case http.StatusMethodNotAllowed:
		return "The requested method " + method + " is not allowed for this URL."
	case http.StatusPreconditionFailed:
		return "The precondition on the request for this URL evaluated to false."
	case http.StatusLocked:
		return "The requested resource is currently locked.\nThe lock must be released or proper identification\ngiven before the method can be applied."
	case http.StatusInternalServerError:
		return "The server encountered an internal error or\nmisconfiguration and was unable to complete\nyour request.</p>\n<p>Please contact the server administrator at \n [no address given] to inform them of the time this error occurred,\n and the actions you performed just before this error.</p>\n<p>More information about this error may be available\nin the server error log."
	case http.StatusNotImplemented:
		return method + " not supported for current URL.<br />\n"
	default:
		return ""
	}
}

func (h *Handler) sendHTML(w http.ResponseWriter, r *http.Request, status int, extra string) {
	if rt, ok := w.(*responseTracker); ok {
		rt.committed = true
		w = rt.ResponseWriter
	}
	w.Header().Set(httpHeaderContentType, htmlErrorType)
	w.WriteHeader(status)
	methodName := ""
	if r != nil {
		methodName = r.Method
	}
	if methodName == http.MethodHead {
		return
	}
	method := html.EscapeString(methodName)
	escapedExtra := html.EscapeString(extra)
	escapedMsg := html.EscapeString(http.StatusText(status))
	escapedStatus := html.EscapeString(strconv.Itoa(status))
	detail := htmlStatusDetail(status, method, escapedExtra)
	separator := "<hr>\n"
	if h != nil && h.HideSignature {
		separator = ""
	}
	body := "<!DOCTYPE HTML PUBLIC \"-//W3C//DTD HTML 4.01//EN\" \"http://www.w3.org/TR/html4/strict.dtd\">\n" +
		"<html><head>\n<title>" + escapedStatus + " " + escapedMsg + "</title>\n</head><body>\n" +
		"<h1>" + escapedMsg + "</h1>\n<p>" + detail + "</p>\n" +
		separator + "</body></html>\n"
	_, _ = io.WriteString(w, body)
}

type responseTracker struct {
	http.ResponseWriter
	committed bool
}

func (rt *responseTracker) WriteHeader(statusCode int) {
	rt.committed = true
	rt.ResponseWriter.WriteHeader(statusCode)
}

func (rt *responseTracker) Write(p []byte) (int, error) {
	w := rt.ResponseWriter
	if !rt.committed {
		ct := w.Header().Get(httpHeaderContentType)
		if ct == "" {
			ct = octetStreamType
		}
		w.Header().Set(httpHeaderContentType, ct)
		rt.committed = true
	}
	// Pass streaming ResponseWriter.Write errors through directly (Tier 1).
	return w.Write(p) //nolint:wrapcheck // caller-owned streaming http.ResponseWriter
}

func (rt *responseTracker) Unwrap() http.ResponseWriter {
	return rt.ResponseWriter
}

func isNilResponseWriter(w http.ResponseWriter) bool {
	if w == nil {
		return true
	}
	switch rv := reflect.ValueOf(w); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can wrap a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// ServeHTTP opens a separate authenticated RA session for each request.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isNilResponseWriter(w) {
		return
	}
	if h == nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	if r == nil || r.URL == nil {
		h.sendHTML(w, r, http.StatusBadRequest, "")
		return
	}
	rt := &responseTracker{ResponseWriter: w}
	w = rt
	defer h.recoverPanic(rt, r)
	if r.Body == nil {
		r.Body = http.NoBody
	}
	if h.MaxRequestSize > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, h.MaxRequestSize)
	}
	// httpd.h:197-198 LimitRequestFieldSize; ra_serf/commit.c:1450-1468
	// retries a DELETE with a lock-token-list body after a 400.
	for _, v := range r.Header.Values(davHeaderIf) {
		if len("If: ")+len(v) > maxIfHeaderBytes {
			h.sendHTML(w, r, http.StatusBadRequest, "Size of a request header field exceeds server limit.")
			return
		}
	}
	loc, ok := h.locate(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	repo, e := repos.OpenWithOptions(ctx, loc.dir, repos.OpenOptions{
		Cache:          h.Cache,
		RepCacheDriver: h.RepCacheDriver,
	})
	if e != nil {
		h.openFailed(w, r, loc.dir)
		return
	}
	defer func() { _ = repo.Close() }()
	root := uri(loc.mount)
	base := "http://localhost" + root
	s, e := ralocal.NewSession(repo, base, base)
	if e != nil {
		http.Error(w, "cannot open session", http.StatusInternalServerError)
		return
	}
	defer func() { _ = s.Close() }()
	q := &request{Session: s, repository: repo, hideSignature: h.HideSignature, denyRecursiveRoot: h.DenyRecursiveRoot, ctx: ctx, r: r, w: w, root: root, repo: loc.name, indexXSLT: h.IndexXSLT, v2: !h.DisableV2, logger: h.Logger}
	if e = q.resolve(loc.path); e == nil {
		if !q.authorize(h) {
			return
		}
		e = q.serve(h.DisableV2) //nolint:contextcheck // request carries r.Context() in q.ctx
	}
	if e != nil {
		h.writeError(w, r, q, e)
	}
}

// recoverPanic is deferred by ServeHTTP. It answers a panic that happens before the response.
func (h *Handler) recoverPanic(rt *responseTracker, r *http.Request) {
	rec := recover()
	if rec == nil {
		return
	}
	if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
		panic(http.ErrAbortHandler)
	}
	// Never log raw panic values or request headers/credentials.
	logger := h.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Error("dav: request panic")
	if rt.committed {
		panic(http.ErrAbortHandler)
	}
	hdr := rt.Header()
	hdr.Del("Content-Length")
	hdr.Del("Content-Encoding")
	hdr.Del("Content-Disposition")
	hdr.Del("ETag")
	hdr.Del("Last-Modified")
	hdr.Del("Accept-Ranges")
	h.sendHTML(rt, r, http.StatusInternalServerError, "")
}

// location is the repository that a request URL selects.
type location struct {
	dir, name string
	mount     string // URL path of the repository root
	path      string // rest of the URL path below mount
}

// locate reports false after answering a URL that selects no repository.
func (h *Handler) locate(w http.ResponseWriter, r *http.Request) (location, bool) {
	mount := strings.TrimSuffix(h.MountPath, "/")
	p := strings.TrimSuffix(r.URL.Path, "/")
	if p != mount && !strings.HasPrefix(p, mount+"/") || strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") {
		http.NotFound(w, r)
		return location{}, false
	}
	if !valid(p) {
		rejectPath(w, r, p)
		return location{}, false
	}
	p = strings.TrimPrefix(strings.TrimPrefix(p, mount), "/")
	dir := h.RootPath
	name := filepath.Base(dir)
	if (dir == "") == (h.ParentPath == "") {
		http.Error(w, "configure one repository root", http.StatusInternalServerError)
		return location{}, false
	}
	if h.ParentPath != "" {
		if p == "" && h.ListParentPath {
			h.parentIndex(w, r)
			return location{}, false
		}
		name, p, _ = strings.Cut(p, "/")
		if !filepath.IsLocal(name) || name == "." || !validRepoSegment.MatchString(name) {
			http.NotFound(w, r)
			return location{}, false
		}
		dir = filepath.Join(h.ParentPath, name)
		mount += "/" + name
	}
	return location{dir: dir, name: name, mount: mount, path: p}, true
}

func rejectPath(w http.ResponseWriter, r *http.Request, p string) {
	// mod_dav_svn/repos.c:2931,4133. COPY validates Destination in target.
	if (r.Method == "MKCOL" || r.Method == "PUT") && hasControl(p) {
		sendError(w, http.StatusBadRequest, svn.ErrFSPathSyntax, "Request specifies an invalid path.")
	} else {
		http.NotFound(w, r)
	}
}

// openFailed answers a request for a repository that cannot be opened.
func (h *Handler) openFailed(w http.ResponseWriter, r *http.Request, dir string) {
	if h.Access != nil {
		if _, ok := h.login(w, r, false); !ok {
			return
		}
	}
	if strings.HasPrefix(h.AuthzFile, "^/") {
		if h.Access != nil && h.Access.Verify != nil {
			w.Header().Set("WWW-Authenticate", basicRealm)
		}
		h.sendHTML(w, r, http.StatusForbidden, "")
		return
	}
	// mod_dav_svn/repos.c:2475-2487: sanitize storage errors.
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		sendError(w, http.StatusNotFound, svn.ErrAPRNoEnt, "Could not find the requested SVN filesystem")
	} else {
		http.NotFound(w, r)
	}
}

// resolve reads the repository state and the resource that p names.
func (q *request) resolve(p string) error {
	var e error
	if q.youngest, e = q.LatestRevision(q.ctx); e != nil {
		return e
	}
	if q.uuid, e = q.UUID(q.ctx); e != nil {
		return e
	}
	label := q.r.Header.Get(davxml.Label)
	// version.c:1113 disables Label selection for REPORT.
	if q.r.Method == "REPORT" {
		label = ""
	}
	q.resource, e = parseResource(p, label, q.youngest)
	return e
}

// openResource opens the transaction of a transaction resource.
func (q *request) openResource() error {
	switch {
	case q.id == "":
		return nil
	case q.kind == "act":
		if q.r.Method != "MKACTIVITY" && q.r.Method != "DELETE" {
			return httpError(http.StatusMethodNotAllowed)
		}
		return nil
	case q.kind == "wbl" && q.r.Method != "PROPPATCH":
		return httpError(http.StatusMethodNotAllowed)
	default:
		return q.openTxn()
	}
}

func (q *request) serve(disableV2 bool) error {
	// mod_dav_svn/repos.c:get_resource opens the requested revision root after
	// authz, returning 404 + E160006 (SVN_ERR_FS_NO_SUCH_REVISION) for any
	// revisioned special URL (!svn/rev, !svn/bln, !svn/rvr, !svn/bc, !svn/ver,
	// or Label header) whose revision exceeds youngest, across all methods.
	if q.rev > q.youngest {
		return svn.ErrFSNoSuchRevision
	}
	if e := q.openResource(); e != nil {
		return e
	}
	switch q.r.Method {
	case "MKACTIVITY", "CHECKOUT", "POST", "PUT", "DELETE", "COPY", "MKCOL", "MERGE", "PROPPATCH":
		return q.writeRequest()
	case "LOCK", "UNLOCK":
		return q.lockRequest()
	case "OPTIONS":
		return q.options(disableV2)
	case "PROPFIND":
		return q.propfind()
	case "GET", "HEAD":
		if q.id != "" {
			return svn.ErrFSNotFound
		}
		return q.get()
	case "REPORT":
		return q.report()
	default:
		q.w.Header().Set("Allow", "OPTIONS,GET,HEAD,PROPFIND,REPORT")
		q.w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
}

func davErrorStatus(code svn.Code) int {
	switch code { //nolint:exhaustive // only DAV-mapped SVN error codes override 500
	case svn.ErrAuthzUnwritable, svn.ErrAuthzUnreadable, svn.ErrAuthzRootUnreadable, svn.ErrRANotAuthorized:
		return http.StatusForbidden
	case svn.ErrFSAlreadyExists:
		return http.StatusMethodNotAllowed
	case svn.ErrRAOutOfDate, svn.ErrFSConflict:
		return http.StatusConflict
	case svn.ErrFSLockOwnerMismatch, svn.ErrFSPathAlreadyLocked:
		return http.StatusLocked
	case svn.ErrFSPropBasevalueMismatch:
		return http.StatusPreconditionFailed
	case svn.ErrFSNoSuchTransaction, svn.ErrFSMalformedTxnID, svn.ErrFSNotFound, svn.ErrFSNoSuchRevision:
		return http.StatusNotFound
	case svn.ErrUnsupportedFeature:
		return http.StatusNotImplemented
	case svn.ErrIncorrectParams:
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// mod_dav_svn/util.c:139-166. Only protocol and hook messages are public.
func isPublicDAVError(code svn.Code) bool {
	switch code { //nolint:exhaustive // only protocol and hook error messages are exposed
	case svn.ErrReposPostUnlockHookFailed, svn.ErrFSAlreadyExists, svn.ErrReposHookFailure,
		svn.ErrRAOutOfDate, svn.ErrFSBadLockToken, svn.ErrFSLockOwnerMismatch,
		svn.ErrChecksumMismatch, svn.ErrFSConflict, svn.ErrReposDisabledFeature:
		return true
	default:
		return false
	}
}

func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, q *request, e error) {
	if q.started {
		panic(http.ErrAbortHandler)
	}
	if _, ok := errors.AsType[*http.MaxBytesError](e); ok {
		h.sendHTML(w, r, http.StatusRequestEntityTooLarge, "")
		return
	}
	code, _ := svn.ErrorCode(e)
	status := davErrorStatus(code)
	message := http.StatusText(status)
	if isPublicDAVError(code) {
		message = e.Error()
	}
	if de, ok := errors.AsType[davError](e); ok {
		status, message, code = de.status, de.message, svn.ErrRADAVRequestFailed
	}
	if h.Logger != nil {
		// Use typed integer slog attributes so request-derived errors can never
		// inject control characters or newlines into structured logs.
		h.Logger.LogAttrs(q.ctx, slog.LevelDebug, "DAV request failed",
			slog.Int("status", status),
			slog.Int("code", int(code)),
		)
	}
	// repos.c:4243-4250: COPY errors identify the missing destination, not the source URI.
	copyTargetMissing := code == svn.ErrFSNotFound && r.Method == "COPY" && q.tree != nil && q.txn != nil
	if copyTargetMissing {
		message = fmt.Sprintf("File not found: transaction '%s', path '/%s'", q.txn.Name(), q.name)
	}
	// mod_dav delegates these errors to httpd. Omit its server signature.
	if htmlStatus, ok := errors.AsType[httpError](e); ok {
		h.sendHTML(w, r, int(htmlStatus), "")
		return
	}
	if r.Method == "LOCK" && (code == svn.ErrFSPathAlreadyLocked || code == svn.ErrFSNotFile || code == svn.ErrFSOutOfDate) {
		message = e.Error()
	}
	if shouldSendHTMLStatus(r.Method, status, code, copyTargetMissing) {
		h.sendHTML(w, r, status, "")
		return
	}
	status, message = refineDAVErrorMessage(r.Method, q, e, status, code, message)
	sendError(w, status, code, message)
}

func shouldSendHTMLStatus(method string, status int, code svn.Code, copyTargetMissing bool) bool {
	if status == http.StatusForbidden || code == svn.ErrFSNoSuchTransaction {
		return true
	}
	if code == svn.ErrFSPathAlreadyLocked && method != "LOCK" {
		return true
	}
	return code == svn.ErrFSNotFound && method != "REPORT" && !copyTargetMissing
}

const noSuchRevision = "No such revision "

func refineDAVErrorMessage(method string, q *request, e error, status int, code svn.Code, message string) (int, string) {
	switch {
	case code == svn.ErrUnsupportedFeature:
		return status, "The requested report is unknown"
	case code == svn.ErrFSNoSuchRevision:
		// A report names a revision of its own, not that of the URL.
		if se, ok := errors.AsType[*svn.Error](e); ok && se != nil && strings.HasPrefix(se.Message, noSuchRevision) {
			return status, se.Message
		}
		return status, fmt.Sprintf(noSuchRevision+"%d", q.rev)
	case method == "COPY" && code == svn.ErrFSPathSyntax:
		return http.StatusBadRequest, "Request specifies an invalid path."
	case method == "REPORT":
		if public, ok := errors.AsType[*svn.Error](e); ok && public != nil && (code == svn.ErrFSPathSyntax || code == svn.ErrFSNotFile || code == svn.ErrFSNotFound) {
			return status, public.Message
		}
	}
	return status, message
}

func sendError(w http.ResponseWriter, status int, code svn.Code, message string) {
	w.Header().Set(httpHeaderContentType, xmlType)
	w.WriteHeader(status)
	// util.c:775-794. ra_serf's multistatus parser needs explicit prefixes.
	fmt.Fprintf(w, declaration+`<D:error xmlns:D="%s" xmlns:m="http://apache.org/dav/xmlns" xmlns:C="%s"><C:error/><m:human-readable errcode="%d">
%s
</m:human-readable></D:error>`, davxml.DAV, davxml.SVN, code, escape(message))
}

func (q *request) requestAllowed() bool {
	p := "/" + q.name
	switch q.kind {
	case "vcc", "me", "bln", "rev", "txn", "vtxn", "act", "wbl":
		p = ""
	}
	// mod_authz_svn.c:596-672,799-816. MERGE needs write access somewhere.
	need := authz.Read
	if q.writing() {
		need = authz.Write
	}
	switch q.r.Method {
	case "COPY", "DELETE":
		need |= authz.Recursive
	case "MERGE":
		p = ""
	}
	return q.allowed(p, need)
}

// Once streaming has begun the only safe error response is to abort the
// transfer, not append an XML error to file contents or a partial REPORT.
func (q *request) Write(p []byte) (int, error) {
	if !q.started && q.r.Method == "REPORT" {
		q.w.Header().Set(httpHeaderContentType, xmlType)
		vary := httpEncodingAccept
		if q.r.Header.Get(davxml.Label) != "" {
			vary = davxml.Label + "," + vary
		}
		q.w.Header().Set(httpHeaderVary, vary)
	}
	q.started = true
	// Pass streaming ResponseWriter.Write errors through directly (Tier 1).
	return q.w.Write(p) //nolint:wrapcheck // caller-owned streaming http.ResponseWriter
}

func (q *request) decode(v any) error {
	body := q.r.Body
	if body == nil {
		body = http.NoBody
	}
	return decodeXML(xml.NewDecoder(http.MaxBytesReader(q.w, body, maxDAVXMLRequestBytes)), v)
}

func decodeXML(d *xml.Decoder, v any) error {
	if e := d.Decode(v); e != nil {
		if _, isMaxBytes := errors.AsType[*http.MaxBytesError](e); errors.Is(e, io.EOF) || isMaxBytes {
			return e //nolint:wrapcheck // callers tell an empty or oversized body from malformed XML
		}
		return svn.ErrIncorrectParams
	}
	if !errors.Is(d.Decode(new(any)), io.EOF) {
		return svn.ErrIncorrectParams
	}
	return nil
}

func (q *request) send(status int, typ string, b *bytes.Buffer) {
	h := q.w.Header()
	h.Set(httpHeaderContentType, typ)
	h.Set(httpHeaderContentLength, strconv.Itoa(b.Len()))
	q.w.WriteHeader(status)
	if q.r.Method != http.MethodHead {
		_, _ = b.WriteTo(q.w)
	}
}

// mod_dav_svn/repos.c:88-114 treats a file in an intermediate component as missing.
func (q *request) resourceKind() (svn.NodeKind, error) {
	k, e := q.CheckPath(q.ctx, q.name, q.rev)
	if code, _ := svn.ErrorCode(e); code == svn.ErrFSNotDirectory {
		return svn.NodeNone, nil
	}
	return k, e
}

// version.c: get_vsn_options and get_option.
func (q *request) options(v1 bool) error {
	h := q.w.Header()
	for _, v := range []string{"1,2", "version-control,checkout,working-resource", "merge,baseline,activity,version-controlled-collection"} {
		h.Add(davxml.DAVHeader, v)
	}
	addCapabilities(h, "depth log-revprops atomic-revprops partial-replay inherited-props inline-props reverse-file-revs list mergeinfo")
	h.Set("MS-Author-Via", davxml.DAVHeader)
	kind := svn.NodeFile
	switch q.kind {
	case "", "rvr", "bc":
		var err error
		kind, err = q.resourceKind()
		if err != nil {
			return err
		}
	}
	allow := "OPTIONS,GET,HEAD,POST,DELETE,PROPFIND,PROPPATCH,COPY,MOVE,"
	if kind == svn.NodeFile {
		allow += "PUT,"
	}
	allow += "LOCK,UNLOCK,CHECKOUT"
	if kind == svn.NodeNone {
		allow = "OPTIONS,MKCOL,PUT,LOCK"
	}
	h.Set(httpHeaderAllow, allow)
	var x struct {
		XMLName  xml.Name  `xml:"DAV: options"`
		Activity *struct{} `xml:"DAV: activity-collection-set"`
	}
	if e := q.decode(&x); e != nil {
		if errors.Is(e, io.EOF) {
			if typ := mappedType(q.name); typ != "" {
				h.Set("Content-Type", typ)
			}
			return nil
		}
		return e
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(declaration + `<D:options-response xmlns:D="` + davxml.DAV + `">` + "\n")
	if x.Activity != nil {
		q.advertise(v1)
		fmt.Fprintf(b, "<D:activity-collection-set><D:href>%s/!svn/act/</D:href></D:activity-collection-set>", escape(q.root))
	}
	b.WriteString("</D:options-response>\n")
	h.Set(httpHeaderVary, httpEncodingAccept)
	q.send(http.StatusOK, xmlType, b)
	return nil
}

func addCapabilities(h http.Header, list string) {
	for c := range strings.FieldsSeq(list) {
		h.Add(davxml.DAVHeader, davxml.DAVSVN+"svn/"+c)
	}
}

// advertise describes the repository to a client that opens a session.
func (q *request) advertise(v1 bool) {
	h := q.w.Header()
	// Preserve svn_dav.h spelling: SVNKit matches OPTIONS header names case-sensitively.
	h[davxml.YoungestRev] = []string{strconv.FormatInt(int64(q.youngest), revnumBase)}
	h[davxml.RepositoryUUID] = []string{q.uuid}
	h[davxml.RepositoryMergeInfo] = []string{"yes"}
	if !v1 {
		addCapabilities(h, "replay-rev-resource")
		h[davxml.RepositoryRoot] = []string{q.root}
		for _, stub := range [7]struct{ header, suffix string }{
			{davxml.MeResource, "me"},
			{davxml.RevRootStub, "rvr"},
			{davxml.RevStub, "rev"},
			{davxml.TxnRootStub, "txr"},
			{davxml.TxnStub, "txn"},
			{davxml.VTxnRootStub, "vtxr"},
			{davxml.VTxnStub, "vtxn"},
		} {
			h[stub.header] = []string{q.root + "/!svn/" + stub.suffix}
		}
		h[davxml.AllowBulkUpdates] = []string{"Prefer"}
		h[davxml.SupportedPosts] = []string{"create-txn", "create-txn-with-props"}
	}
	addCapabilities(h, "ephemeral-txnprops svndiff1 svndiff2 put-result-checksum")
}
