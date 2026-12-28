package dav

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

type byteCount int64

func (n *byteCount) Write(b []byte) (int, error) { *n += byteCount(len(b)); return len(b), nil }

type element struct {
	XMLName xml.Name
	Text    string     `xml:",chardata"`
	Attrs   []xml.Attr `xml:",any,attr"`
	Old     *element   `xml:"old-value"`
}

func (x element) attr(name string) string {
	for _, a := range x.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

type find struct {
	XMLName xml.Name  `xml:"DAV: propfind"`
	Names   *struct{} `xml:"DAV: propname"`
	Prop    *struct {
		Items []element `xml:",any"`
	} `xml:"DAV: prop"`
}

const (
	maxDAVPropXMLBytes = 1_000_000 // httpd's default LimitXMLRequestBody bounds the tag repair buffer
	etagStackBufBytes  = 96
	stackDeadPropSlots = 16
)

func (q *request) decodeProperties(v any) error {
	bodyReader := q.r.Body
	if bodyReader == nil {
		bodyReader = http.NoBody
	}
	buf := acquireBuffer()
	defer releaseBuffer(buf)
	if _, err := buf.ReadFrom(io.LimitReader(bodyReader, maxDAVPropXMLBytes+1)); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			// writeError maps *http.MaxBytesError to 413 Request Entity Too Large.
			return fmt.Errorf("read dav property xml: %w", err)
		}
		return svn.ErrIncorrectParams
	}
	if buf.Len() > maxDAVPropXMLBytes {
		return httpError(http.StatusRequestEntityTooLarge)
	}

	return decodeXML(davxml.PropertyDecoder(buf.Bytes()), v)
}

func (q *request) propfind() error {
	depth := q.r.Header.Get(davxml.Depth)
	if allowed, e := q.checkDepth(depth); e != nil || !allowed {
		return e
	}
	var f find
	if e := q.decodeProperties(&f); e != nil && !errors.Is(e, io.EOF) {
		return e
	}
	if f.Prop != nil {
		for i := range f.Prop.Items {
			// Restore escaped local names across all namespaces (Custom, SVNProp,
			// DAV:, third-party URIs, and unqualified names) before matching or
			// echoing 404 propstats.
			f.Prop.Items[i].XMLName.Local = davxml.UnescapeLocal(f.Prop.Items[i].XMLName.Local)
		}
	}
	if q.r.Header.Get(davxml.Label) != "" {
		q.w.Header().Set("Vary", davxml.Label)
	}
	return q.sendMultistatus(&f, depth == "1")
}

// checkDepth reports false after refusing a recursive walk.
func (q *request) checkDepth(depth string) (bool, error) {
	switch depth {
	case "0", "1":
		return true, nil
	case "", "infinity":
	default:
		return false, svn.ErrIncorrectParams
	}
	// DAVDepthInfinity restricts recursive collection walks, not single files.
	kind, err := q.resourceKind()
	if err != nil {
		return false, err
	}
	if kind != svn.NodeFile {
		q.w.WriteHeader(http.StatusForbidden)
		return false, nil
	}
	return true, nil
}

// sendMultistatus renders the target resource before committing HTTP 207 so
// missing or unauthorized targets still return normal error responses. Depth:0
// (and empty collections) are sent with an exact Content-Length, while non-empty
// Depth:1 collections resolve the final child lock headers in O(1) memory and
// stream each child <D:response> through a pooled 32 KiB writer to keep
// per-request memory O(1) in directory size.
func (q *request) sendMultistatus(f *find, withChildren bool) error {
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(declaration + `<D:multistatus xmlns:D="DAV:"`)
	if f.Prop != nil && slices.ContainsFunc(f.Prop.Items, func(i element) bool { return i.XMLName.Space == davxml.DAVSVN }) {
		b.WriteString(` xmlns:ns1="` + davxml.DAVSVN + `"`)
	}
	b.WriteString(` xmlns:ns0="DAV:">` + "\n")
	children, e := q.response(b, f, q.name)
	if e != nil {
		return e
	}
	if !withChildren || len(children) == 0 {
		b.WriteString("</D:multistatus>\n")
		q.send(http.StatusMultiStatus, xmlType, b)
		return nil
	}
	if e = q.setLastChildLockHeaders(children, f.wantsProp(davxml.DAV, "lockdiscovery")); e != nil {
		return e
	}
	q.w.Header().Set("Content-Type", xmlType)
	q.w.WriteHeader(http.StatusMultiStatus)
	q.started = true
	bw := acquireReportWriter(q)
	defer releaseReportWriter(bw)
	if _, err := bw.Write(b.Bytes()); err != nil {
		return err
	}
	for _, child := range children {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		b.Reset()
		if _, e = q.response(b, f, path.Join(q.name, child.Path)); e != nil {
			return e
		}
		if _, err := bw.Write(b.Bytes()); err != nil {
			return err
		}
	}
	if _, err := bw.WriteString("</D:multistatus>\n"); err != nil {
		return err
	}
	return bw.Flush()
}

// setLastChildLockHeaders scans children in reverse before WriteHeader(207)
// freezes HTTP response headers and applies X-SVN-Lock-Owner and
// X-SVN-Creation-Date from the last locked file in response order, retaining
// O(1) memory regardless of how many files in the directory are locked.
func (q *request) setLastChildLockHeaders(children []svn.Dirent, wantsLock bool) error {
	if !wantsLock {
		return nil
	}
	for _, child := range slices.Backward(children) {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if child.Kind != svn.NodeFile {
			continue
		}
		lock, err := q.GetLock(q.ctx, path.Join(q.name, child.Path))
		if err != nil {
			return err
		}
		if lock != nil {
			q.lockHeaders(lock)
			return nil
		}
	}
	return nil
}

func (q *request) node(name string) (*svn.Dirent, svn.Props, svn.Revnum, error) {
	d, e := q.Stat(q.ctx, name, q.rev)
	if code, _ := svn.ErrorCode(e); code == svn.ErrFSNotDirectory {
		return nil, nil, -1, svn.ErrFSNotFound
	}
	if e != nil {
		return nil, nil, -1, e
	}
	if d == nil {
		return nil, nil, -1, svn.ErrFSNotFound
	}
	props, stable, e := q.NodeMetadata(q.ctx, name, q.rev)
	return d, props, stable, e
}

// mod_dav_svn/util.c:960-1001 drops control characters in unsafe author names.
func (q *request) author(s string) string {
	if strings.HasPrefix(q.r.UserAgent(), "SVN/") {
		if _, enc := davxml.EncodeValue([]byte(s)); enc != "" {
			s = strings.Map(func(r rune) rune {
				if r < 32 || r == 127 {
					return -1
				}
				return r
			}, s)
		}
	}
	return escape(s)
}

func etag(d *svn.Dirent, name string) string {
	var stack [etagStackBufBytes]byte
	buf := stack[:0]
	if want := 6 + 20 + len(name); want > len(stack) {
		buf = make([]byte, 0, want)
	}
	if d.Kind == svn.NodeDir {
		buf = append(buf, 'W', '/')
	}
	buf = append(buf, '"')
	buf = strconv.AppendInt(buf, int64(d.CreatedRev), revnumBase)
	buf = append(buf, '/', '/')
	buf = append(buf, name...)
	buf = append(buf, '"')
	return string(buf)
}

// httpd escapes the response URI with lowercase hex, unlike SVN's checked-in href.
func publicURI(name string) string {
	enc := uri(name)
	pct := strings.IndexByte(enc, '%')
	if pct < 0 {
		return enc
	}
	s := []byte(enc)
	for i := pct; i+2 < len(s); i++ {
		if s[i] == '%' {
			if s[i+1] >= 'A' && s[i+1] <= 'F' {
				s[i+1] += 'a' - 'A'
			}
			if s[i+2] >= 'A' && s[i+2] <= 'F' {
				s[i+2] += 'a' - 'A'
			}
			i += 2
		}
	}
	return string(s)
}
func href(u string) string { return "<D:href>" + escape(u) + "</D:href>" }
func encoded(v []byte, prefix string) (string, string) {
	text, encoding := davxml.EncodeValue(v)
	if encoding != "" {
		return " " + prefix + `encoding="` + encoding + `"`, text
	}
	return "", text
}

// mod_dav_svn/liveprops.c:87-115, between mod_dav's resource type and lock properties.
var liveOrder = [...]string{ //nolint:gochecknoglobals // immutable DAV live-property ordering table
	"resourcetype", "getcontentlength", "getcontenttype", "getetag", "creationdate", "getlastmodified",
	"baseline-collection", "checked-in", "version-controlled-configuration", "version-name", "creator-displayname",
	"baseline-relative-path", "md5-checksum", "repository-uuid", "deadprop-count", "sha1-checksum",
	"supportedlock", "lockdiscovery",
}

func (f *find) wantsProp(ns, key string) bool {
	if f.Prop == nil {
		return true
	}
	target := xml.Name{Space: ns, Local: key}
	return slices.ContainsFunc(f.Prop.Items, func(i element) bool { return i.XMLName == target })
}

func propNSPrefix(ns, key string) string {
	switch ns {
	case davxml.DAV:
		if key == "supportedlock" || key == "lockdiscovery" {
			return "D:"
		}
		return "lp1:"
	case davxml.DAVSVN:
		return "lp2:"
	case davxml.SVNProp:
		return "S:"
	case davxml.Custom:
		return "C:"
	default:
		return ""
	}
}

type propCollector struct {
	f          *find
	ok         strings.Builder
	missing    strings.Builder
	ordered    [len(liveOrder)]string
	seen       map[xml.Name]bool
	props      svn.Props
	children   []svn.Dirent
	d          *svn.Dirent
	hrefURI    string
	date       string
	author     string
	lockXML    string
	collection bool
	wantsLock  bool
}

func (pc *propCollector) add(ns, key, attrs, value string) {
	n := xml.Name{Space: ns, Local: key}
	pc.seen[n] = true
	if !pc.f.wantsProp(ns, key) {
		return
	}
	tag := propNSPrefix(ns, key) + key
	if pc.f.Names != nil {
		value = ""
		attrs = ""
	}
	line := "<" + tag + attrs + "/>\n"
	if value != "" {
		line = "<" + tag + attrs + ">" + value + "</" + tag + ">\n"
	}
	if ns == davxml.DAV || ns == davxml.DAVSVN {
		if idx := slices.Index(liveOrder[:], key); idx >= 0 {
			pc.ordered[idx] += line
			return
		}
	}
	pc.ok.WriteString(line)
}

func (pc *propCollector) live(k, v string)   { pc.add(davxml.DAV, k, "", v) }
func (pc *propCollector) vendor(k, v string) { pc.add(davxml.DAVSVN, k, "", v) }

// Keep duplicate getcontenttype values for allprop: httpd also contributes the public MIME mapping.
func (q *request) response(b *bytes.Buffer, f *find, name string) ([]svn.Dirent, error) {
	pc := acquirePropCollector(f, q.root+"/!svn/"+q.kind, f.wantsProp(davxml.DAV, "lockdiscovery"))
	defer releasePropCollector(pc)
	bln := fmt.Sprintf("%s/!svn/bln/%d", q.root, q.rev)
	if err := q.collectResourceProps(pc, name, bln); err != nil {
		return nil, err
	}
	if err := q.collectDeadAndCommonProps(pc); err != nil {
		return nil, err
	}
	if err := q.collectLockAndFallbackType(pc, name); err != nil {
		return nil, err
	}
	pc.writeXML(b)
	children := pc.children
	pc.children = nil
	return children, nil
}

func (q *request) collectResourceProps(pc *propCollector, name, bln string) error {
	var err error
	switch q.kind {
	// deadprops.c:120-156 and liveprops.c:365-405,628-700.
	case "txn", "vtxn":
		pc.hrefURI += "/" + publicURI(q.id)
		pc.props, err = q.txn.Properties(q.ctx)
		if err != nil {
			return fmt.Errorf("read txn props: %w", err)
		}
		// libsvn_fs/fs-loader.c:964-972: don't expose private transaction flags.
		delete(pc.props, "svn:check-ood")
		delete(pc.props, "svn:check-locks")
		delete(pc.props, "svn:client-date")
		return nil
	case "vcc", "me":
		if q.kind == "vcc" {
			pc.hrefURI += "/default"
		}
		pc.live("checked-in", href(bln))
		return nil
	case "rev", "bln":
		pc.hrefURI = bln
		pc.props, err = q.RevProps(q.ctx, q.rev)
		if err != nil {
			return fmt.Errorf("read rev props: %w", err)
		}
		pc.live("resourcetype", "<D:baseline/>")
		pc.live("getetag", "")
		pc.live("baseline-collection", href(fmt.Sprintf("%s/!svn/bc/%d/", q.root, q.rev)))
		pc.live("version-name", strconv.FormatInt(int64(q.rev), revnumBase))
		return nil
	default:
		return q.collectNodeResourceProps(pc, name, bln)
	}
}

func (q *request) collectNodeResourceProps(pc *propCollector, name, bln string) error {
	stable, orphanLocked, err := q.loadPropTargetNode(pc, name)
	if err != nil || orphanLocked {
		return err
	}
	pc.date, pc.author = string(pc.props["svn:entry:committed-date"]), string(pc.props["svn:entry:last-author"])
	for k := range pc.props {
		if strings.HasPrefix(k, "svn:entry:") {
			delete(pc.props, k)
		}
	}
	if err := q.resolveNodeHrefAndMeta(pc, name); err != nil {
		return err
	}
	pc.collection = pc.d.Kind == svn.NodeDir && q.kind != "ver"
	if pc.collection {
		if err := q.loadCollectionChildren(pc, name); err != nil {
			return err
		}
		pc.hrefURI = strings.TrimSuffix(pc.hrefURI, "/") + "/"
		pc.live("resourcetype", "<D:collection/>")
		pc.live("getcontenttype", q.indexType())
	} else {
		q.addNonCollectionTypeAndSize(pc)
	}
	q.addNodeVersionAndETag(pc, name, bln, stable)
	return q.addCommittedFileChecksums(pc, name)
}

func (q *request) loadPropTargetNode(pc *propCollector, name string) (svn.Revnum, bool, error) {
	if q.tree != nil {
		return -1, false, q.loadTxnPropNode(pc, name)
	}
	d, props, stable, err := q.node(name)
	// lock.c:590-640: a deleted path can retain its lock after --no-unlock.
	if errors.Is(err, svn.ErrFSNotFound) && q.kind == "" && pc.wantsLock {
		l, lockErr := q.GetLock(q.ctx, name)
		if lockErr != nil {
			return -1, false, fmt.Errorf("get lock %s: %w", name, lockErr)
		}
		if l != nil {
			q.lockHeaders(l)
			pc.lockXML = activeLock(l, "0")
			pc.hrefURI = q.root + "/" + publicURI(name)
			return -1, true, nil
		}
	}
	if err != nil {
		return -1, false, err
	}
	pc.d, pc.props = d, props
	return stable, false, nil
}

func (q *request) loadTxnPropNode(pc *propCollector, name string) error {
	p := "/" + name
	kind, err := q.tree.CheckPath(q.ctx, p)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return svn.ErrFSNotFound
	}
	cr, err := q.createdRev(p)
	if err != nil {
		return err
	}
	pc.d = &svn.Dirent{Kind: kind, CreatedRev: cr, Size: -1}
	if kind == svn.NodeFile {
		if err = q.measureAndHashTxnFile(pc, p); err != nil {
			return err
		}
	}
	pc.props, err = q.tree.NodeProps(q.ctx, p)
	return err
}

func (q *request) measureAndHashTxnFile(pc *propCollector, p string) error {
	wantLen := pc.f.wantsProp(davxml.DAV, "getcontentlength")
	wantMD5 := pc.f.wantsProp(davxml.DAVSVN, "md5-checksum")
	wantSHA1 := pc.f.wantsProp(davxml.DAVSVN, "sha1-checksum")
	if !wantLen && !wantMD5 && !wantSHA1 {
		return nil
	}
	if !wantLen {
		if summer, ok := q.tree.(interface {
			FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error)
		}); ok {
			return recordStoredTxnChecksums(q.ctx, summer, pc, p, wantMD5, wantSHA1)
		}
	}
	var n byteCount
	writers := make([]io.Writer, 0, 3)
	writers = append(writers, &n)
	var md, sha hash.Hash
	if wantMD5 {
		md = md5.New()
		writers = append(writers, md)
	}
	if wantSHA1 {
		sha = sha1.New()
		writers = append(writers, sha)
	}
	if err := q.tree.FileContents(q.ctx, p, io.MultiWriter(writers...)); err != nil {
		return err
	}
	pc.d.Size = int64(n)
	if md != nil {
		var mdBuf [md5.Size]byte
		pc.vendor("md5-checksum", hex.EncodeToString(md.Sum(mdBuf[:0])))
	}
	if sha != nil {
		var shaBuf [sha1.Size]byte
		pc.vendor("sha1-checksum", hex.EncodeToString(sha.Sum(shaBuf[:0])))
	}
	return nil
}

func recordStoredTxnChecksums(
	ctx context.Context,
	summer interface {
		FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error)
	},
	pc *propCollector,
	p string,
	wantMD5, wantSHA1 bool,
) error {
	if wantMD5 {
		sum, err := summer.FileChecksum(ctx, p, svn.ChecksumMD5)
		if err != nil {
			return err
		}
		if sum != nil {
			pc.vendor("md5-checksum", sum.Hex())
		}
	}
	if wantSHA1 {
		sum, err := summer.FileChecksum(ctx, p, svn.ChecksumSHA1)
		if err != nil {
			return err
		}
		if sum != nil {
			pc.vendor("sha1-checksum", sum.Hex())
		}
	}
	return nil
}

func (q *request) resolveNodeHrefAndMeta(pc *propCollector, name string) error {
	switch {
	case q.tree != nil:
		pc.hrefURI += "/" + publicURI(q.id)
		pc.author = "###error###"
		if pc.d.CreatedRev.IsValid() {
			rp, err := q.RevProps(q.ctx, pc.d.CreatedRev)
			if err != nil {
				return err
			}
			pc.date, pc.author = string(rp[props.Date]), string(rp[props.Author])
		}
	case q.kind == "":
		pc.hrefURI = q.root
	default:
		pc.hrefURI += "/" + strconv.FormatInt(int64(q.rev), revnumBase)
	}
	pc.hrefURI += "/" + publicURI(name)
	return nil
}

func (q *request) loadCollectionChildren(pc *propCollector, name string) error {
	if name != q.name || q.r.Header.Get(davxml.Depth) != "1" {
		return nil
	}
	if q.tree != nil {
		entries, err := q.tree.DirEntries(q.ctx, "/"+name)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if ctxErr := q.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if q.allowed(path.Join("/", name, entry.Name), authz.Read) {
				pc.children = append(pc.children, svn.Dirent{Path: entry.Name, Kind: entry.Kind})
			}
		}
		return nil
	}
	var err error
	pc.children, _, _, err = q.GetDir(q.ctx, name, q.rev, svn.DirentKind)
	return err
}

func (q *request) addNonCollectionTypeAndSize(pc *propCollector) {
	pc.live("resourcetype", "")
	length := strconv.FormatInt(pc.d.Size, 10)
	if pc.d.Kind == svn.NodeDir {
		length = "###error###"
		pc.children = nil
	}
	pc.live("getcontentlength", length)
	typ := string(pc.props[props.MIMEType])
	if typ == "" {
		typ = xmlType
		if strings.HasPrefix(q.r.UserAgent(), "SVN/") {
			typ = "text/plain"
		}
	}
	pc.live("getcontenttype", escape(typ))
}

func (q *request) addNodeVersionAndETag(pc *propCollector, name, bln string, stable svn.Revnum) {
	if q.kind == "ver" {
		pc.hrefURI = bln
		pc.d.Kind = svn.NodeFile
	} else if q.tree == nil {
		pc.live("checked-in", href(fmt.Sprintf("%s/!svn/ver/%d/%s", q.root, stable, uri(name))))
		pc.live("version-controlled-configuration", href(q.root+"/!svn/vcc/default"))
		pc.vendor("baseline-relative-path", escape(name))
		// liveprops.c:765 returns presence, not the count, since 1.9.
		if len(pc.props) > 0 {
			pc.vendor("deadprop-count", "1")
		} else {
			pc.vendor("deadprop-count", "0")
		}
	}
	if q.tree != nil {
		pc.live("getetag", "")
	} else {
		pc.live("getetag", strings.ReplaceAll(escape(etag(pc.d, name)), "&#34;", `"`))
	}
	pc.live("version-name", strconv.FormatInt(int64(pc.d.CreatedRev), revnumBase))
}

func (q *request) addCommittedFileChecksums(pc *propCollector, name string) error {
	if pc.d.Size < 0 || q.tree != nil {
		return nil
	}
	for _, kind := range [2]svn.ChecksumKind{svn.ChecksumMD5, svn.ChecksumSHA1} {
		propKey := kind.String() + "-checksum"
		if !pc.f.wantsProp(davxml.DAVSVN, propKey) {
			continue
		}
		sum, err := q.FileChecksum(q.ctx, name, q.rev, kind)
		if err != nil {
			return err
		}
		if sum != nil {
			pc.vendor(propKey, sum.Hex())
		}
	}
	return nil
}

func (q *request) collectDeadAndCommonProps(pc *propCollector) error {
	var keyStack [stackDeadPropSlots]string
	keys := keyStack[:0]
	if len(pc.props) > len(keyStack) {
		keys = make([]string, 0, len(pc.props))
	}
	for k := range pc.props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		wire := davxml.WireName(k)
		// Non-XML skel keys (e.g. spaces or markup delimiters stored via
		// create-txn-with-props; see TestTxnPropNames) cannot be serialized as
		// XML element names and are skipped. Syntactically valid XML property
		// names requested by the client (including allprop/propname) that exceed
		// the DAV XML tag-size ceiling fail explicitly rather than returning an
		// incomplete 200 OK property set that could cause svnsync CopyRevProps
		// to delete existing properties on a mirror.
		if !davxml.ValidPropertyTagSyntax(wire.Local) {
			continue
		}
		if !pc.f.wantsProp(wire.Space, wire.Local) {
			continue
		}
		if !davxml.ValidPropertyTag(wire.Local) {
			return davError{http.StatusInternalServerError, "Stored property name exceeds DAV XML tag limit."}
		}
		a, v := encoded(pc.props[k], "V:")
		pc.add(wire.Space, wire.Local, a, v)
	}
	q.addCommitMetadata(pc)
	pc.vendor("repository-uuid", escape(q.uuid))
	if !pc.collection {
		pc.live("supportedlock", "<D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>")
	}
	return nil
}

func (q *request) addCommitMetadata(pc *propCollector) {
	if pc.d == nil && (pc.props == nil || q.stub()) {
		return
	}
	if pc.d == nil {
		pc.date, pc.author = string(pc.props[props.Date]), string(pc.props[props.Author])
	}
	if pc.date != "" {
		pc.live("creationdate", escape(pc.date))
		if t, err := svn.ParseDate(strings.TrimSpace(pc.date)); err == nil {
			pc.live("getlastmodified", t.UTC().Format(http.TimeFormat))
		}
	}
	if pc.author != "" {
		pc.live("creator-displayname", q.author(pc.author))
	}
}

func (q *request) collectLockAndFallbackType(pc *propCollector, name string) error {
	var lock *svn.Lock
	if pc.d != nil && pc.d.Kind == svn.NodeFile && pc.wantsLock {
		var err error
		lock, err = q.GetLock(q.ctx, name)
		if err != nil {
			return err
		}
	}
	if !q.started {
		q.lockHeaders(lock)
	}
	if lock != nil {
		pc.lockXML = activeLock(lock, "0")
	}
	pc.live("lockdiscovery", pc.lockXML)
	if pc.f.Prop == nil && pc.d != nil && !pc.collection && q.kind != "ver" {
		if typ := mappedType(name); typ != "" {
			pc.live("getcontenttype", typ)
		}
	}
	return nil
}

func (pc *propCollector) writeXML(b *bytes.Buffer) {
	b.WriteString("<D:response")
	if pc.f.Prop == nil || pc.ok.Len() > 0 {
		b.WriteString(` xmlns:S="` + davxml.SVNProp + `" xmlns:C="` + davxml.Custom + `" xmlns:V="` + davxml.DAVSVN + `"`)
	}
	if pc.ordered != [len(liveOrder)]string{} {
		b.WriteString(` xmlns:lp1="DAV:" xmlns:lp2="` + davxml.DAVSVN + `"`)
		for _, line := range pc.ordered {
			pc.ok.WriteString(line)
		}
	}
	pc.writeMissingProps(b)
	b.WriteString(">\n" + href(pc.hrefURI) + "\n")
	writePropstatBlock(b, &pc.ok, "200 OK")
	writePropstatBlock(b, &pc.missing, "404 Not Found")
	b.WriteString("</D:response>\n")
}

func writePropstatBlock(b *bytes.Buffer, body *strings.Builder, status string) {
	if body.Len() == 0 {
		return
	}
	b.WriteString("<D:propstat>\n<D:prop>\n")
	b.WriteString(body.String())
	b.WriteString("</D:prop>\n<D:status>HTTP/1.1 ")
	b.WriteString(status)
	b.WriteString("</D:status>\n</D:propstat>\n")
}

func (pc *propCollector) writeMissingProps(b *bytes.Buffer) {
	if pc.f.Prop == nil {
		return
	}
	spaces := make(map[string]int)
	for _, el := range pc.f.Prop.Items {
		n := el.XMLName
		if pc.seen[n] || !davxml.ValidPropertyTag(n.Local) {
			continue
		}
		if n.Space == "" {
			fmt.Fprintf(&pc.missing, "<%s/>\n", n.Local)
			continue
		}
		idx, found := spaces[n.Space]
		if !found {
			idx = len(spaces)
			spaces[n.Space] = idx
			fmt.Fprintf(b, ` xmlns:g%d="%s"`, idx, escape(n.Space))
		}
		fmt.Fprintf(&pc.missing, "<g%d:%s/>\n", idx, n.Local)
	}
}
