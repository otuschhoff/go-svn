package dav

import (
	"bufio"
	"bytes"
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
	"github.com/otuschhoff/go-svn/internal/errctx"
	subst "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

func (q *request) diffVersion() int {
	best, quality := 0, 0.0
	for token := range strings.SplitSeq(q.r.Header.Get("Accept-Encoding")+","+q.r.Header.Get("Accept"), ",") {
		k, opt, _ := strings.Cut(strings.TrimSpace(token), ";")
		v, ok := map[string]int{"svndiff": 0, "svndiff1": 1, "svndiff2": 2}[k]
		if !ok {
			continue
		}
		weight := 1.0
		if opt != "" {
			weight, _ = strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(opt), "q="), 64)
		}
		if weight > quality || weight == quality && weight > 0 && v > best {
			best, quality = v, weight
		}
	}
	return best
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
			if recover() != nil {
				logger := q.logger
				if logger == nil {
					logger = slog.Default()
				}
				logger.Error("dav: stream panic")
				err = errors.New("dav: stream panic")
			}
			_ = w.CloseWithError(err)
		}()
		_, _, err = q.GetFile(q.ctx, a.name, a.rev, w, false)
	}()
	return r
}

func (q *request) sendDelta(base resource, w delta.WindowHandler) error {
	srcInfo, e := q.Stat(q.ctx, base.name, base.rev)
	if e != nil {
		return errctx.Wrap("stat delta base", e)
	}
	if srcInfo == nil || srcInfo.Kind != svn.NodeFile {
		return svn.ErrFSNotFound
	}
	src := q.fulltext(base)
	defer func() { _ = src.Close() }()
	dst := q.fulltext(q.resource)
	defer func() { _ = dst.Close() }()
	_, e = delta.SendStream(src, dst, w)
	return e //nolint:wrapcheck // propagate window handler failures unchanged to the stream caller
}

func (q *request) indexType() string {
	if q.indexXSLT != "" {
		return "text/xml"
	}
	return "text/html; charset=UTF-8"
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

// mod_dav_svn/repos.c:2231-2252,3718-3771. Check each child as a GET.
func (h *Handler) parentIndex(w http.ResponseWriter, r *http.Request) {
	user, ok := h.requestUser(w, r, true)
	if !ok {
		return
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
	w.Header().Set("Content-Type", "text/html; charset=UTF-8")
	if r.Method == "HEAD" {
		return
	}
	fmt.Fprint(w, "<html><head><title>Collection of Repositories</title></head>\n<body>\n <h2>Collection of Repositories</h2>\n <ul>\n")
	ctx := r.Context()
	for _, d := range dirs {
		if ctx.Err() != nil {
			return
		}
		dir := filepath.Join(h.ParentPath, d.Name())
		if info, e := os.Stat(dir); e != nil || !info.IsDir() {
			continue
		}
		if !h.parentEntryAllowed(ctx, dir, d.Name(), user) {
			continue
		}
		fmt.Fprintf(w, "  <li><a href=\"%s/\">%s/</a></li>\n", escape(uri(d.Name())), escape(d.Name()))
	}
	fmt.Fprint(w, " </ul>\n</body></html>")
}

func (h *Handler) parentEntryAllowed(ctx context.Context, dir, name, user string) bool {
	if h.AuthzFile == "" || h.Access.member(user) {
		return true
	}
	q := request{ctx: ctx, youngest: svn.InvalidRevnum}
	if strings.HasPrefix(h.AuthzFile, "^/") {
		repo, err := repos.OpenWithOptions(ctx, dir, repos.OpenOptions{
			Cache:          h.Cache,
			RepCacheDriver: h.RepCacheDriver,
		})
		if err != nil {
			return false
		}
		defer func() { _ = repo.Close() }()
		q.repository = repo
	}
	rules, err := q.loadRules(h.AuthzFile)
	return err == nil && rules.Check(name, "/", h.Access.username(user), authz.Read)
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
	if r.Host != "" {
		target.Scheme = "http"
		if r.TLS != nil {
			target.Scheme = "https"
		}
		target.Host = r.Host
	}
	loc := target.String()
	if !isValidRedirect(loc, r.Host) {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, loc, http.StatusMovedPermanently)
}

// repos.c: set_headers, deliver and deliver_directory.
func (q *request) get() error {
	switch q.kind {
	case "me", "vcc", "rev", "bln":
		q.w.WriteHeader(http.StatusConflict)
		return nil
	}
	h := q.w.Header()
	query := q.r.URL.Query()
	n := query.Get("p")
	if n != "" {
		peg, e := revision(n)
		if e != nil {
			return e
		}
		q.rev = peg
	}
	if query.Has("r") {
		work, e := revision(query.Get("r"))
		if e != nil || work > q.rev {
			return svn.ErrIncorrectParams
		}
		if work < q.rev {
			return q.redirectRevision(work, query)
		}
	}
	d, props, _, e := q.node(q.name)
	if e != nil {
		return e
	}
	q.getHeaders(h, d, n != "")
	if q.r.Header.Get("If-None-Match") == h.Get("ETag") {
		q.w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if d.Kind == svn.NodeDir {
		return q.getDirectory(h, n)
	}
	return q.getFile(h, d, props, query.Get("kw") == "1")
}

func (q *request) getHeaders(h http.Header, d *svn.Dirent, pinned bool) {
	h.Set("Cache-Control", "max-age=0")
	// mod_dav_svn/repos.c:3199-3217: listings include dynamic, authz-filtered data.
	if d.Kind == svn.NodeFile && (q.kind != "" || pinned) {
		h.Set("Cache-Control", "max-age=604800")
	}
	if q.kind == "" && !d.Time.IsZero() {
		h.Set("Last-Modified", d.Time.UTC().Format(http.TimeFormat))
	}
	h.Set("ETag", etag(d, q.name))
	h.Set("Accept-Ranges", "bytes")
}

func (q *request) redirectRevision(work svn.Revnum, query url.Values) error {
	locations, e := q.GetLocations(q.ctx, q.name, q.rev, []svn.Revnum{work})
	if e != nil {
		return errctx.Wrap("locate earlier revision", e)
	}
	loc, ok := locations[work]
	if !ok {
		return svn.ErrFSNotFound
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
		return svn.ErrIncorrectParams
	}
	http.Redirect(q.w, q.r, to, status)
	return nil
}

func (q *request) getDirectory(h http.Header, peg string) error {
	if !strings.HasSuffix(q.r.URL.Path, "/") {
		redirectDir(q.w, q.r)
		return nil
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	title := fmt.Sprintf("%s - Revision %d: /%s", escape(q.repo), q.rev, escape(q.name))
	children, _, _, e := q.GetDir(q.ctx, q.name, q.rev, svn.DirentKind)
	if e != nil {
		return errctx.Wrap("list directory", e)
	}
	typ := q.indexType()
	xmlListing := q.indexXSLT != ""
	if xmlListing {
		fmt.Fprintf(b, `<?xml version="1.0"?>
<?xml-stylesheet type="text/xsl" href="%s"?>
%s<svn version="1.15.0 (r1937767)"
     href="https://subversion.apache.org/">
  <index rev="%d" path="/%s" base="%s">
`, escape(q.indexXSLT), indexDTD, q.rev, escape(q.name), escape(q.repo))
	} else {
		fmt.Fprintf(b, "<html><head><title>%s</title></head>\n<body>\n <h2>%s</h2>\n <ul>\n", title, title)
	}
	if q.name != "" || q.root != "" {
		up := "../"
		if peg != "" {
			up += "?p=" + peg
		}
		if xmlListing {
			fmt.Fprintf(b, "    <updir href=\"%s\"/>\n", up)
		} else {
			fmt.Fprintf(b, "  <li><a href=\"%s\">..</a></li>\n", up)
		}
	}
	writeDirectoryEntries(b, children, peg, xmlListing)
	switch {
	case xmlListing:
		b.WriteString("  </index>\n</svn>\n")
	case q.hideSignature:
		b.WriteString(" </ul>\n</body></html>")
	default:
		b.WriteString(" </ul>\n <hr noshade><em>Powered by <a href=\"https://subversion.apache.org/\">Apache Subversion</a> version 1.15.0 (r1937767).</em>\n</body></html>")
	}
	h.Set("Vary", "Accept-Encoding")
	q.send(http.StatusOK, typ, b)
	return nil
}

func writeDirectoryEntries(b *bytes.Buffer, children []svn.Dirent, peg string, xmlListing bool) {
	for _, c := range children {
		label := c.Path
		if c.Kind == svn.NodeDir {
			label += "/"
		}
		link := uri(label)
		if peg != "" {
			link += "?p=" + peg
		}
		if xmlListing {
			fmt.Fprintf(b, "    <%s name=\"%s\" href=\"%s\" />\n", c.Kind, escape(c.Path), escape(link))
		} else {
			fmt.Fprintf(b, "  <li><a href=\"%s\">%s</a></li>\n", escape(link), escape(label))
		}
	}
}

func (q *request) getDelta(h http.Header, base string, a resource) error {
	var out io.Writer = q
	if q.r.Method == "HEAD" {
		out = io.Discard
	}
	buf := bufio.NewWriterSize(out, 32<<10)
	h.Set("Content-Type", davxml.Svndiff)
	h.Set("Vary", davxml.DeltaBase)
	h.Set(davxml.DeltaBase, base)
	if err := q.sendDelta(a, delta.NewSvndiffWriter(buf, q.diffVersion(), -1)); err != nil {
		return err
	}
	return errctx.Wrap("flush svndiff response", buf.Flush())
}

func (q *request) getFile(h http.Header, d *svn.Dirent, props svn.Props, expand bool) error {
	if base := q.r.Header.Get(davxml.DeltaBase); base != "" {
		p, err := q.relative(base)
		if err != nil {
			return err
		}
		a, err := parseResource(p, "", q.youngest)
		if err != nil {
			return err
		}
		if a.kind == "ver" || a.kind == "rvr" || a.kind == "bc" {
			var out io.Writer = q
			if q.r.Method == "HEAD" {
				out = io.Discard
			}
			buf := acquireReportWriter(out)
			defer releaseReportWriter(buf)
			h.Set("Content-Type", davxml.Svndiff)
			h.Set("Vary", davxml.DeltaBase)
			h.Set(davxml.DeltaBase, base)
			if err = q.sendDelta(a, delta.NewSvndiffWriter(buf, q.diffVersion(), -1)); err != nil {
				return err
			}
			return buf.Flush()
		}
	}
	typ := q.fileHeaders(h, props)
	if spec := string(props["svn:keywords"]); spec != "" && expand {
		return q.getExpanded(d, spec)
	}
	h.Set("Content-Length", fmt.Sprint(d.Size))
	if q.r.Method != "HEAD" {
		if strings.HasPrefix(typ, "text/") {
			h.Set("Vary", "Accept-Encoding")
		}
		_, _, err := q.GetFile(q.ctx, q.name, q.rev, q, false)
		return errctx.Wrap("stream file", err)
	}
	return nil
}

func (q *request) fileHeaders(h http.Header, props svn.Props) string {
	typ := string(props["svn:mime-type"])
	isSVNClient := strings.HasPrefix(q.r.UserAgent(), "SVN/")
	if typ == "" && !isSVNClient {
		typ = mappedType(q.name)
	}
	if typ == "" || strings.ContainsAny(typ, "\x00\r\n") {
		typ = "text/plain"
	}
	h.Set("Content-Type", typ)
	if !isSVNClient {
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "sandbox")
	}
	return typ
}

func (q *request) getExpanded(d *svn.Dirent, spec string) error {
	if q.r.Method == "HEAD" {
		return nil
	}
	scheme := "http"
	if q.r.TLS != nil {
		scheme = "https"
	}
	root := scheme + "://" + q.r.Host + q.root
	values := subst.ParseKeywords(spec, subst.KeywordContext{Author: d.LastAuthor, Basename: path.Base(q.name), Date: d.Time, Path: q.name, Revision: d.CreatedRev, RootURL: root, URL: root + "/" + uri(q.name)})
	src := q.fulltext(q.resource)
	defer func() { _ = src.Close() }()
	return errctx.Wrap("expand file keywords", subst.Translate(src, q, "", values, true, false))
}
