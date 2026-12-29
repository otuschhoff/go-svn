package dav

import (
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	subst "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	apacheServerVersion   = "1.15.0 (r1937767)"
	cacheControlDynamic   = "max-age=0"
	cacheControlImmutable = "max-age=604800" // 7 days (mod_dav_svn/repos.c:3204)
	// Directories up to this size are rendered into a small pooled buffer with
	// an exact Content-Length; larger directories stream through a pooled 32 KiB
	// writer to keep per-request memory O(1) in directory size.
	maxBufferedDirEntries = 64

	htmlUTF8Type          = "text/html; charset=UTF-8"
	plainXMLType          = "text/xml"
	plainTextType         = "text/plain"
	headerIfNoneMatch     = "If-None-Match"
	headerETag            = "ETag"
	headerCacheControl    = "Cache-Control"
	headerLastModified    = "Last-Modified"
	headerAcceptRanges    = "Accept-Ranges"
	headerAccept          = "Accept"
	headerLocation        = "Location"
	weakETagPrefix        = "W/"
	maxHostHeaderBytes    = 1024
	minIPv6HostLiteralLen = 2  // "::"
	maxIPv6HostLiteralLen = 45 // "ffff:ffff:ffff:ffff:ffff:ffff:255.255.255.255"
	ipv6GroupCount        = 8
	maxIPv6HexDigits      = 4
	ipv4OctetCount        = 4
	maxIPv4Octet          = 255
	maxQValueMillis       = 1000
	maxQValueFracDigits   = 3
	qValueDecimalBase     = 10
)

var errDAVStreamPanic = errors.New("dav: stream panic")

func (q *request) diffVersion() int {
	best, quality := 0, 0
	for _, headerName := range [2]string{httpEncodingAccept, headerAccept} {
		for _, line := range q.r.Header.Values(headerName) {
			for token := range strings.SplitSeq(line, ",") {
				v, weight, ok := parseSvndiffMediaToken(token)
				if !ok {
					continue
				}
				if weight > quality || weight == quality && weight > 0 && v > best {
					best, quality = v, weight
				}
			}
		}
	}
	return best
}

func parseSvndiffMediaToken(token string) (int, int, bool) {
	k, opt, hasParam := strings.Cut(trimHTTPOWS(token), ";")
	var v int
	switch trimHTTPOWS(k) {
	case "svndiff":
		v = 0
	case "svndiff1":
		v = 1
	case "svndiff2":
		v = 2
	default:
		return 0, 0, false
	}
	if !hasParam {
		return v, maxQValueMillis, true
	}
	qVal, hasQ := strings.CutPrefix(trimHTTPOWS(opt), "q=")
	if !hasQ {
		return 0, 0, false
	}
	weight, ok := parseRFC9110QValue(qVal)
	if !ok {
		return 0, 0, false
	}
	return v, weight, true
}

// parseRFC9110QValue parses an RFC 9110 §12.4.2 qvalue:
//
//	qvalue = ( "0" [ "." 0*3DIGIT ] ) / ( "1" [ "." 0*3("0") ] )
//
// returning an exact weight in [0, 1000] without floating-point rounding.
func parseRFC9110QValue(s string) (int, bool) {
	if len(s) == 0 || (s[0] != '0' && s[0] != '1') {
		return 0, false
	}
	if len(s) == 1 {
		return int(s[0]-'0') * maxQValueMillis, true
	}
	if s[1] != '.' || len(s)-2 > maxQValueFracDigits {
		return 0, false
	}
	frac := s[2:]
	if s[0] == '1' {
		for i := range len(frac) {
			if frac[i] != '0' {
				return 0, false
			}
		}
		return maxQValueMillis, true
	}
	weight := 0
	for i := range maxQValueFracDigits {
		weight *= qValueDecimalBase
		if i < len(frac) {
			c := frac[i]
			if c < '0' || c > '9' {
				return 0, false
			}
			weight += int(c - '0')
		}
	}
	return weight, true
}

func (q *request) relative(raw string) (string, error) {
	u, e := url.Parse(raw)
	if e != nil || !valid(u.Path) && !valid(strings.TrimSuffix(u.Path, "/")) {
		return "", svn.ErrIncorrectParams
	}
	root, _ := url.PathUnescape(q.root)
	p := strings.TrimSuffix(u.Path, "/")
	if p == root {
		return "", nil
	}
	if !strings.HasPrefix(p, root+"/") {
		return "", svn.ErrIncorrectParams
	}
	return p[len(root)+1:], nil
}

// Adapt RA's push API to the streaming delta and substitution readers.
// Callers close the pipe even when the target ends before the source.
func (q *request) fulltext(a resource) *io.PipeReader {
	r, w := io.Pipe()
	go func() {
		var err error
		defer func() {
			if recovered := recover(); recovered != nil {
				// Never log raw panic values or request payloads/credentials (matches recoverPanic).
				logger := q.logger
				if logger == nil {
					logger = slog.Default()
				}
				logger.Error("dav: stream panic")
				err = errDAVStreamPanic
			}
			_ = w.CloseWithError(err)
		}()
		_, _, err = q.GetFile(q.ctx, a.name, a.rev, w, false)
	}()
	return r
}

func (q *request) sendDelta(base resource, w delta.WindowHandler) error {
	src := q.fulltext(base)
	defer func() { _ = src.Close() }()
	dst := q.fulltext(q.resource)
	defer func() { _ = dst.Close() }()
	_, e := delta.SendStream(src, dst, w)
	return e
}

func (q *request) indexType() string {
	if q.indexXSLT != "" {
		return plainXMLType
	}
	return htmlUTF8Type
}

// repos.c: emit_collection_head.
const indexDTD = `<!DOCTYPE svn [
  <!ELEMENT svn   (index)>
  <!ATTLIST svn   version CDATA #REQUIRED
                  href    CDATA #REQUIRED>
  <!ELEMENT index (updir?, (file | dir)*)>
  <!ATTLIST index name    CDATA #IMPLIED
                  path    CDATA #IMPLIED
                  rev     CDATA #IMPLIED
                  base    CDATA #IMPLIED>
  <!ELEMENT updir EMPTY>
  <!ATTLIST updir href    CDATA #REQUIRED>
  <!ELEMENT file  EMPTY>
  <!ATTLIST file  name    CDATA #REQUIRED
                  href    CDATA #REQUIRED>
  <!ELEMENT dir   EMPTY>
  <!ATTLIST dir   name    CDATA #REQUIRED
                  href    CDATA #REQUIRED>
]>
`

func isDirOrSymlinkDir(path string, entry os.DirEntry) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&os.ModeSymlink == 0 {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// mod_dav_svn/repos.c:2231-2252,3718-3771. Check each child as a GET.
func (h *Handler) parentIndex(w http.ResponseWriter, r *http.Request) {
	user := ""
	if h.Access != nil {
		var ok bool
		user, ok = h.login(w, r, true)
		if !ok {
			return
		}
	} else if h.User != nil {
		user = h.User(r)
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		w.Header().Set("Allow", "GET,HEAD")
		h.sendHTML(w, r, http.StatusMethodNotAllowed, "")
		return
	}
	if !strings.HasSuffix(r.URL.Path, "/") {
		redirectDir(w, r)
		return
	}
	dirs, err := os.ReadDir(h.ParentPath)
	if err != nil {
		h.sendHTML(w, r, http.StatusInternalServerError, "")
		return
	}
	w.Header().Set(httpHeaderContentType, htmlUTF8Type)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	bw := acquireReportWriter(w)
	defer releaseReportWriter(bw)
	_, _ = bw.WriteString("<html><head><title>Collection of Repositories</title></head>\n<body>\n <h2>Collection of Repositories</h2>\n <ul>\n")
	ctx := r.Context()
	diskRules, diskRulesFailed := h.preloadParentAuthz(ctx, user)
	for _, d := range dirs {
		if ctx.Err() != nil {
			return
		}
		name := d.Name()
		if !filepath.IsLocal(name) || name == "." || !validRepoSegment.MatchString(name) {
			continue
		}
		dir := filepath.Join(h.ParentPath, name)
		if !isDirOrSymlinkDir(dir, d) || diskRulesFailed || !h.parentEntryAllowed(ctx, dir, name, user, diskRules) {
			continue
		}
		_, _ = fmt.Fprintf(bw, "  <li><a href=\"%s/\">%s/</a></li>\n", escape(uri(name)), escape(name))
	}
	_, _ = bw.WriteString(" </ul>\n</body></html>")
	_ = bw.Flush()
}

func (h *Handler) preloadParentAuthz(ctx context.Context, user string) (*authz.Authz, bool) {
	if h.AuthzFile == "" || strings.HasPrefix(h.AuthzFile, "^/") || h.Access.member(user) {
		return nil, false
	}
	rules, err := server.LoadAuthzFile(ctx, nil, svn.InvalidRevnum, h.AuthzFile)
	return rules, err != nil
}

func (h *Handler) parentEntryAllowed(ctx context.Context, dir, name, user string, preloaded *authz.Authz) bool {
	if h.AuthzFile == "" || h.Access.member(user) {
		return true
	}
	rules := preloaded
	if rules == nil {
		repo, err := repos.OpenWithOptions(ctx, dir, repos.OpenOptions{
			Cache:          h.Cache,
			RepCacheDriver: h.RepCacheDriver,
		})
		if err != nil {
			return false
		}
		defer func() { _ = repo.Close() }()
		rules, err = server.LoadAuthzFile(ctx, repo, svn.InvalidRevnum, h.AuthzFile)
		if err != nil {
			return false
		}
	}
	return rules.Check(name, "/", h.Access.username(user), authz.Read)
}

func isValidRedirect(loc, expectedHost string) bool {
	if strings.HasPrefix(loc, "/") {
		return !strings.HasPrefix(loc, "//") && !strings.HasPrefix(loc, `/\`)
	}
	parsed, err := url.Parse(loc)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && expectedHost != "" && parsed.Host == expectedHost
}

func redirectDir(w http.ResponseWriter, r *http.Request) {
	cleaned := path.Clean("/"+r.URL.Path) + "/"
	if cleaned == "//" {
		cleaned = "/"
	}
	target := url.URL{
		Path:     cleaned,
		RawQuery: r.URL.RawQuery,
	}
	host := ""
	if validHTTPRequestHost(r.Host) {
		host = r.Host
		target.Scheme = "http"
		if r.TLS != nil {
			target.Scheme = "https"
		}
		target.Host = host
	}
	loc := target.String()
	if !isValidRedirect(loc, host) {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, loc, http.StatusMovedPermanently)
}

// validHTTPRequestHost validates r.Host as an RFC 3986 §3.2.2 host [ ":" port ]
// authority (without userinfo, zone identifiers, slashes, queries, fragments,
// whitespace, or control bytes) with zero heap allocations.
func validHTTPRequestHost(host string) bool {
	if host == "" || len(host) > maxHostHeaderBytes {
		return false
	}
	if strings.HasPrefix(host, "[") {
		closeIdx := strings.IndexByte(host, ']')
		if closeIdx <= 1 || !validIPv6Literal(host[1:closeIdx]) {
			return false
		}
		rest := host[closeIdx+1:]
		return rest == "" || (rest[0] == ':' && validDecimalPort(rest[1:]))
	}
	regName, port, hasColon := strings.Cut(host, ":")
	if regName == "" || (hasColon && !validDecimalPort(port)) {
		return false
	}
	for i := range len(regName) {
		b := regName[i]
		if b <= ' ' || b >= 0x7f || strings.IndexByte("/\\@?#[]\"<>^`{|}%", b) >= 0 {
			return false
		}
	}
	return true
}

func validDecimalPort(port string) bool {
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}

func validIPv6Literal(s string) bool {
	if len(s) < minIPv6HostLiteralLen || len(s) > maxIPv6HostLiteralLen {
		return false
	}
	head, tail, compressed := strings.Cut(s, "::")
	if !compressed {
		groups, ok := countIPv6Groups(s, true)
		return ok && groups == ipv6GroupCount
	}
	if strings.Contains(tail, "::") {
		return false
	}
	headGroups, ok := countIPv6Groups(head, false)
	if !ok {
		return false
	}
	tailGroups, ok := countIPv6Groups(tail, tail != "")
	return ok && headGroups+tailGroups < ipv6GroupCount
}

func countIPv6Groups(part string, allowIPv4 bool) (int, bool) {
	if part == "" {
		return 0, true
	}
	groups := 0
	for len(part) > 0 {
		tok, rest, hasMore := strings.Cut(part, ":")
		if tok == "" || (hasMore && rest == "") {
			return 0, false
		}
		if !hasMore && allowIPv4 && strings.IndexByte(tok, '.') >= 0 {
			if !validIPv4Dotted(tok) || groups+2 > ipv6GroupCount {
				return 0, false
			}
			return groups + 2, true
		}
		if !validIPv6HexToken(tok) || groups+1 > ipv6GroupCount {
			return 0, false
		}
		groups++
		part = rest
	}
	return groups, true
}

func validIPv6HexToken(tok string) bool {
	if len(tok) == 0 || len(tok) > maxIPv6HexDigits {
		return false
	}
	for i := range len(tok) {
		b := tok[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') && (b < 'A' || b > 'F') {
			return false
		}
	}
	return true
}

func validIPv4Dotted(s string) bool {
	for idx := range ipv4OctetCount {
		tok := s
		if idx < ipv4OctetCount-1 {
			var ok bool
			tok, s, ok = strings.Cut(s, ".")
			if !ok {
				return false
			}
		} else if strings.IndexByte(tok, '.') >= 0 {
			return false
		}
		if len(tok) == 0 || len(tok) > 3 || (len(tok) > 1 && tok[0] == '0') {
			return false
		}
		val := 0
		for i := range len(tok) {
			if tok[i] < '0' || tok[i] > '9' {
				return false
			}
			val = val*revnumBase + int(tok[i]-'0')
		}
		if val > maxIPv4Octet {
			return false
		}
	}
	return true
}

// ifNoneMatchMatches evaluates RFC 9110 §13.1.2 If-None-Match header values
// using weak entity-tag comparison (RFC 9110 §8.8.3.2) and "*" wildcard
// matching with zero heap allocations, preserving commas inside quoted ETags.
func ifNoneMatchMatches(headerValues []string, currentETag string) bool {
	currentOpaque := strings.TrimPrefix(currentETag, weakETagPrefix)
	if len(headerValues) == 0 || currentOpaque == "" {
		return false
	}
	for _, raw := range headerValues {
		if matchIfNoneMatchField(raw, currentOpaque) {
			return true
		}
	}
	return false
}

func trimHTTPOWS(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

func matchIfNoneMatchField(s, currentOpaque string) bool {
	s = trimHTTPOWS(s)
	if s == "*" {
		return true
	}
	for s != "" {
		if s[0] == ',' {
			s = trimHTTPOWS(s[1:])
			continue
		}
		candidate := strings.TrimPrefix(s, weakETagPrefix)
		if strings.HasPrefix(candidate, currentOpaque) {
			after := trimHTTPOWS(candidate[len(currentOpaque):])
			if after == "" || after[0] == ',' {
				return true
			}
		}
		var ok bool
		s, ok = skipEntityTagElement(candidate)
		if !ok {
			return false
		}
	}
	return false
}

func skipEntityTagElement(candidate string) (string, bool) {
	if candidate == "" || candidate[0] != '"' {
		return "", false
	}
	closeQuote := strings.IndexByte(candidate[1:], '"')
	if closeQuote < 0 {
		return "", false
	}
	after := trimHTTPOWS(candidate[closeQuote+2:])
	if after == "" {
		return "", true
	}
	if after[0] != ',' {
		return "", false
	}
	return trimHTTPOWS(after[1:]), true
}

func (q *request) writeNonDeliverableGetOrHead() bool {
	switch q.kind {
	case "rev", "bln":
		if q.r.Method == http.MethodHead {
			q.w.Header().Set(headerCacheControl, cacheControlImmutable)
			q.w.WriteHeader(http.StatusOK)
			return true
		}
		q.w.WriteHeader(http.StatusConflict)
		return true
	case "me", "vcc":
		if q.r.Method == http.MethodHead {
			q.w.WriteHeader(http.StatusOK)
			return true
		}
		q.w.WriteHeader(http.StatusConflict)
		return true
	default:
		return false
	}
}

// repos.c: set_headers, deliver and deliver_directory.
func (q *request) get() error {
	if q.writeNonDeliverableGetOrHead() {
		return nil
	}
	query := q.r.URL.Query()
	peg := query.Get("p")
	if peg != "" {
		rev, e := revision(peg)
		if e != nil {
			return e
		}
		q.rev = rev
	}
	if query.Has("r") {
		if redirected, e := q.redirectRevision(query); e != nil || redirected {
			return e
		}
	}
	d, props, _, e := q.node(q.name)
	if e != nil {
		return e
	}
	q.setNodeHeaders(d, peg != "")
	if ifNoneMatchMatches(q.r.Header.Values(headerIfNoneMatch), q.w.Header().Get(headerETag)) {
		q.w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if d.Kind == svn.NodeDir {
		return q.getDir(peg)
	}
	if base := q.r.Header.Get(davxml.DeltaBase); base != "" {
		if sent, deltaErr := q.getDelta(base); deltaErr != nil || sent {
			return deltaErr
		}
	}
	return q.getFile(d, props, query.Get("kw") == "1")
}

func (q *request) setNodeHeaders(d *svn.Dirent, pegged bool) {
	h := q.w.Header()
	h.Set(headerCacheControl, cacheControlDynamic)
	// mod_dav_svn/repos.c:3199-3217: listings include dynamic, authz-filtered data.
	if d.Kind == svn.NodeFile && (q.kind != "" || pegged) {
		h.Set(headerCacheControl, cacheControlImmutable)
	}
	if q.kind == "" && !d.Time.IsZero() {
		h.Set(headerLastModified, d.Time.UTC().Format(http.TimeFormat))
	}
	h.Set(headerETag, etag(d, q.name))
	h.Set(headerAcceptRanges, "bytes")
}

// redirectRevision sends the client to the path the node had in the older revision r.
// It reports false when r is the peg revision, so there is nothing to redirect.
func (q *request) redirectRevision(query url.Values) (bool, error) {
	work, e := revision(query.Get("r"))
	if e != nil || work > q.rev {
		return false, svn.ErrIncorrectParams
	}
	if work == q.rev {
		return false, nil
	}
	locations, e := q.GetLocations(q.ctx, q.name, q.rev, []svn.Revnum{work})
	if e != nil {
		return false, e
	}
	loc, ok := locations[work]
	if !ok {
		return false, svn.ErrFSNotFound
	}
	status := http.StatusFound
	if query.Get("p") != "" {
		status = http.StatusMovedPermanently
	}
	encodedLoc := path.Clean("/" + q.root + "/" + uri(strings.TrimPrefix(loc, "/")))
	to := fmt.Sprintf("%s?p=%d", encodedLoc, work)
	if query.Get("kw") == "1" {
		to += "&kw=1"
	}
	if !isValidRedirect(to, "") {
		return false, svn.ErrIncorrectParams
	}
	http.Redirect(q.w, q.r, to, status)
	return true, nil
}

// getDir lists a directory. Links keep the peg revision of the request.
// Small directories use a pooled buffer with exact Content-Length; larger
// directories stream HTML/XML incrementally through a pooled 32 KiB writer to
// avoid double-buffering large listings in memory.
func (q *request) getDir(peg string) error {
	if !strings.HasSuffix(q.r.URL.Path, "/") {
		redirectDir(q.w, q.r)
		return nil
	}
	children, _, _, e := q.GetDir(q.ctx, q.name, q.rev, svn.DirentKind)
	if e != nil {
		return e
	}
	query := ""
	if peg != "" {
		query = "?p=" + peg
	}
	q.w.Header().Set("Vary", "Accept-Encoding")
	if len(children) <= maxBufferedDirEntries {
		b := acquireBuffer()
		defer releaseBuffer(b)
		if err := q.writeDirIndex(b, children, query); err != nil {
			return err
		}
		q.send(http.StatusOK, q.indexType(), b)
		return nil
	}
	q.w.Header().Set("Content-Type", q.indexType())
	q.w.WriteHeader(http.StatusOK)
	q.started = true
	if q.r.Method == http.MethodHead {
		return nil
	}
	bw := acquireReportWriter(q)
	defer releaseReportWriter(bw)
	if err := q.writeDirIndex(bw, children, query); err != nil {
		return err
	}
	return bw.Flush()
}

func (q *request) writeDirIndex(w io.Writer, children []svn.Dirent, query string) error {
	if q.indexXSLT != "" {
		return q.writeXMLIndex(w, children, query)
	}
	return q.writeHTMLIndex(w, children, query)
}

func (q *request) writeXMLIndex(b io.Writer, children []svn.Dirent, query string) error {
	if _, err := fmt.Fprintf(b, `<?xml version="1.0"?>
<?xml-stylesheet type="text/xsl" href="%s"?>
%s<svn version="%s"
     href="https://subversion.apache.org/">
  <index rev="%d" path="/%s" base="%s">
`, escape(q.indexXSLT), indexDTD, apacheServerVersion, q.rev, escape(q.name), escape(q.repo)); err != nil {
		return err
	}
	if q.name != "" || q.root != "" {
		if _, err := fmt.Fprintf(b, "    <updir href=\"../%s\"/>\n", query); err != nil {
			return err
		}
	}
	for _, c := range children {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if _, err := fmt.Fprintf(b, "    <%s name=\"%s\" href=\"%s\" />\n", c.Kind, escape(c.Path), escape(uri(indexLabel(c))+query)); err != nil {
			return err
		}
	}
	_, err := io.WriteString(b, "  </index>\n</svn>\n")
	return err
}

func (q *request) writeHTMLIndex(b io.Writer, children []svn.Dirent, query string) error {
	title := fmt.Sprintf("%s - Revision %d: /%s", escape(q.repo), q.rev, escape(q.name))
	if _, err := fmt.Fprintf(b, "<html><head><title>%s</title></head>\n<body>\n <h2>%s</h2>\n <ul>\n", title, title); err != nil {
		return err
	}
	if q.name != "" || q.root != "" {
		if _, err := fmt.Fprintf(b, "  <li><a href=\"../%s\">..</a></li>\n", query); err != nil {
			return err
		}
	}
	for _, c := range children {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		label := indexLabel(c)
		if _, err := fmt.Fprintf(b, "  <li><a href=\"%s\">%s</a></li>\n", escape(uri(label)+query), escape(label)); err != nil {
			return err
		}
	}
	if q.hideSignature {
		_, err := io.WriteString(b, " </ul>\n</body></html>")
		return err
	}
	_, err := io.WriteString(b, " </ul>\n <hr noshade><em>Powered by <a href=\"https://subversion.apache.org/\">Apache Subversion</a> version "+apacheServerVersion+".</em>\n</body></html>")
	return err
}

func indexLabel(c svn.Dirent) string {
	if c.Kind == svn.NodeDir {
		return c.Path + "/"
	}
	return c.Path
}

// getDelta sends the file as svndiff against base. It reports false when base is not a
// revision resource and the client must get the full text.
func (q *request) getDelta(base string) (bool, error) {
	p, err := q.relative(base)
	if err != nil {
		return false, err
	}
	a, err := parseResource(p, "", q.youngest)
	if err != nil {
		return false, err
	}
	if a.kind != "ver" && a.kind != "rvr" && a.kind != "bc" {
		return false, nil
	}
	srcInfo, err := q.Stat(q.ctx, a.name, a.rev)
	if err != nil {
		return false, err
	}
	if srcInfo == nil || srcInfo.Kind != svn.NodeFile {
		return false, svn.ErrFSNotFound
	}
	var out io.Writer = q
	if q.r.Method == http.MethodHead {
		out = io.Discard
	}
	buf := acquireReportWriter(out)
	defer releaseReportWriter(buf)
	h := q.w.Header()
	h.Set(httpHeaderContentType, davxml.Svndiff)
	h.Set(httpHeaderVary, davxml.DeltaBase)
	h.Set(davxml.DeltaBase, base)
	if err = q.sendDelta(a, delta.NewSvndiffWriter(buf, q.diffVersion(), zlib.DefaultCompression)); err != nil {
		return false, err
	}
	if err = buf.Flush(); err != nil {
		return false, err
	}
	if q.r.Method == http.MethodHead {
		q.w.WriteHeader(http.StatusOK)
	}
	return true, nil
}

func (q *request) contentType(props svn.Props, svnClient bool) string {
	typ := string(props[subst.MIMEType])
	if typ == "" && !svnClient {
		typ = mappedType(q.name)
	}
	if typ == "" || strings.ContainsAny(typ, "\x00\r\n") {
		typ = plainTextType
	}
	return typ
}

func (q *request) getFile(d *svn.Dirent, props svn.Props, expand bool) error {
	h := q.w.Header()
	isSVNClient := strings.HasPrefix(q.r.UserAgent(), svnUserAgentPrefix)
	typ := q.contentType(props, isSVNClient)
	h.Set(httpHeaderContentType, typ)
	if !isSVNClient {
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "sandbox")
	}
	if strings.HasPrefix(typ, "text/") {
		h.Set(httpHeaderVary, httpEncodingAccept)
	}
	if spec := string(props[subst.Keywords]); spec != "" && expand {
		return q.getExpanded(d, spec)
	}
	h.Set(httpHeaderContentLength, strconv.FormatInt(d.Size, 10))
	if q.r.Method == http.MethodHead {
		q.w.WriteHeader(http.StatusOK)
		return nil
	}
	_, _, e := q.GetFile(q.ctx, q.name, q.rev, q, false)
	return e
}

func (q *request) getExpanded(d *svn.Dirent, spec string) error {
	if q.r.Method == http.MethodHead {
		q.w.WriteHeader(http.StatusOK)
		return nil
	}
	scheme := "http"
	if q.r.TLS != nil {
		scheme = "https"
	}
	host := "localhost"
	if validHTTPRequestHost(q.r.Host) {
		host = q.r.Host
	}
	root := scheme + "://" + host + q.root
	values := subst.ParseKeywords(spec, subst.KeywordContext{Author: d.LastAuthor, Basename: path.Base(q.name), Date: d.Time, Path: q.name, Revision: d.CreatedRev, RootURL: root, URL: root + "/" + uri(q.name)})
	src := q.fulltext(q.resource)
	defer func() { _ = src.Close() }()
	return subst.Translate(src, q, "", values, true, false)
}
