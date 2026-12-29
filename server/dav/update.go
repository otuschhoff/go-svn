package dav

import (
	"bufio"
	"compress/zlib"
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	updateReportHeader = declaration + `<S:update-report xmlns:S="` + davxml.SVN + `" xmlns:D="` + davxml.DAV + `" xmlns:V="` + davxml.DAVSVN + `"`
	updateReportFooter = "</S:update-report>\n"
	updateTxDeltaEnd   = "</S:txdelta>"
	specialStubBC      = "bc"
	specialStubVer     = "ver"
	specialStubRvr     = "rvr"
	resourceKindMe     = "me"
)

// reports/update.c drives a repository reporter with an XML delta editor.
func (q *request) update(b *bufio.Writer, x *report) error {
	if !x.has(reportElemSrcPath) || !x.has(reportElemEntry) {
		return svn.ErrIncorrectParams
	}
	src, e := q.relative(x.get(reportElemSrcPath))
	if e != nil {
		return svn.ErrIncorrectParams
	}
	d, e := depth(x.get(reportElemDepth))
	if e != nil {
		return e
	}
	if !x.has(reportElemDepth) && x.get(reportElemRecursive) == reportValNo {
		d = svn.DepthFiles
	}
	base := q.URL()
	ctx := q.ctx
	if e = q.Reparent(ctx, base+"/"+uri(src)); e != nil {
		return e
	}
	target := x.get(reportElemUpdateTarget)
	rev := x.rev(reportElemTargetRevision)
	if !rev.IsValid() {
		rev = q.youngest
	}
	meta, e := q.OpenUpdateMetaReader(ctx, rev)
	if e != nil {
		return e
	}
	ed := &updateEditor{
		q: q, b: b, meta: meta, rev: rev, dst: src, target: target, escapedRoot: escape(q.root),
		bulk: x.SendAll == reportValTrue, inline: x.SendAll == reportValTrue || x.get("include-props") == reportValYes,
	}
	rp, e := ed.beginReport(ctx, x, base, d)
	if e != nil {
		return e
	}
	defer func() { _ = editcleanup.AbortReport(ctx, rp) }()
	// BeginReport captured the source. Checked-in URLs refer to repository paths.
	if e = q.Reparent(ctx, base); e != nil {
		return e
	}
	if e = ed.readReport(ctx, rp, base, x.Items); e != nil {
		return e
	}
	// Write the XML header only after all request inputs have been validated.
	if e = ed.writeHeader(); e != nil {
		return e
	}
	if e = rp.FinishReport(ctx); e != nil {
		return e
	}
	_, err := b.WriteString(updateReportFooter)
	return err
}

func (ed *updateEditor) writeHeader() error {
	if _, err := ed.b.WriteString(updateReportHeader); err != nil {
		return err
	}
	if ed.bulk {
		if _, err := ed.b.WriteString(` send-all="true"`); err != nil {
			return err
		}
	}
	if ed.inline {
		if _, err := ed.b.WriteString(` inline-props="true"`); err != nil {
			return err
		}
	}
	return ed.b.WriteByte('>')
}

// beginReport selects the operation that the request arguments describe.
func (ed *updateEditor) beginReport(ctx context.Context, x *report, base string, d svn.Depth) (ra.Reporter, error) {
	q := ed.q
	copyfrom, ignore := x.get("send-copyfrom-args") == reportValYes, x.get("ignore-ancestry") == reportValYes
	if !x.has(reportElemDstPath) {
		if !ed.bulk && !copyfrom && !ignore {
			return q.DoStatus(ctx, ed.target, ed.rev, d, ed)
		}
		return q.DoUpdate(ctx, ed.rev, ed.target, d, copyfrom, ignore, ed)
	}
	dst, e := q.relative(x.get(reportElemDstPath))
	if e != nil {
		return nil, e
	}
	ed.switched = true
	ed.dst = dst
	if ed.target != "" {
		// reports/update.c:789-799: split anchor/target switches telescope dst by
		// dirname while mapping the target subtree itself to dst.
		ed.dst = strings.TrimPrefix(path.Dir("/"+dst), "/")
		ed.links = map[string]string{ed.target: dst}
	}
	dstURL := base + "/" + uri(dst)
	if copyfrom {
		return q.DoSwitch(ctx, ed.rev, ed.target, d, dstURL, true, ignore, ed)
	}
	return q.DoDiff(ctx, ed.rev, ed.target, d, ignore, ed.bulk && x.get("text-deltas") != reportValNo, dstURL, ed)
}

// readReport passes the working copy state described by the request to rp.
func (ed *updateEditor) readReport(ctx context.Context, rp ra.Reporter, base string, items []element) error {
	for i := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		el := &items[i]
		if el.XMLName.Space != davxml.SVN {
			continue
		}
		var e error
		switch el.XMLName.Local {
		case reportElemMissing:
			e = rp.DeletePath(ctx, el.Text)
		case reportElemEntry:
			e = ed.reportEntry(ctx, rp, base, el)
		}
		if e != nil {
			return e
		}
	}
	return nil
}

func (ed *updateEditor) reportEntry(ctx context.Context, rp ra.Reporter, base string, i *element) error {
	n, err := revision(i.attr("rev"))
	if err != nil {
		return err
	}
	dep, err := depth(i.attr(reportElemDepth))
	if err != nil {
		return err
	}
	empty, token := i.attr("start-empty") == reportValTrue, i.attr("lock-token")
	link := i.attr("linkpath")
	if link == "" {
		return rp.SetPath(ctx, i.Text, n, dep, empty, token)
	}
	if strings.Contains(link, "://") {
		v, linkErr := ed.q.relative(link)
		if linkErr != nil {
			return linkErr
		}
		link = "/" + v
	}
	if !valid(link) || !strings.HasPrefix(link, "/") {
		return svn.ErrIncorrectParams
	}
	if err := rp.LinkPath(ctx, i.Text, base+uri(link), n, dep, empty, token); err != nil {
		return err
	}
	if !ed.switched {
		if ed.links == nil {
			ed.links = map[string]string{}
		}
		// reports/update.c:977-984: reported entry paths are relative to update-target.
		ed.links[path.Join(ed.target, i.Text)] = strings.TrimPrefix(link, "/")
	}
	return nil
}

type updateEditor struct {
	q                      *request
	b                      *bufio.Writer
	meta                   *ralocal.UpdateMetaReader
	dst, target            string
	escapedRoot            string
	rev                    svn.Revnum
	bulk, inline, switched bool
	links                  map[string]string
	numBuf                 [24]byte
}
type item struct {
	*updateEditor
	tag, shaHex, baseHex string
	added, changed       bool
}
type (
	directory struct{ *item }
	file      struct{ *item }
)

func (ed *updateEditor) SetTargetRevision(_ context.Context, n svn.Revnum) error {
	_, err := fmt.Fprintf(ed.b, `<S:target-revision rev="%d"/>`, n)
	return err
}

func (ed *updateEditor) OpenRoot(_ context.Context, n svn.Revnum) (delta.DirEditor, error) {
	i, e := ed.open("", "directory", n, nil)
	return directory{i}, e
}
func (*updateEditor) CloseEdit(context.Context) error { return nil }
func (*updateEditor) AbortEdit(context.Context) error { return nil }

func (ed *updateEditor) writeInt(n int64) error {
	_, err := ed.b.Write(strconv.AppendInt(ed.numBuf[:0], n, revnumBase))
	return err
}

func (ed *updateEditor) writeOpenHeader(p, tag string, added bool, n svn.Revnum, copyfrom *delta.CopySource) error {
	if _, err := ed.b.WriteString("<S:"); err != nil {
		return err
	}
	if _, err := ed.b.WriteString(tag); err != nil {
		return err
	}
	if p != "" {
		if err := ed.writeAttr(" name", escape(path.Base(p))); err != nil {
			return err
		}
	}
	if !added {
		if err := ed.writeRevAttr(" rev", n); err != nil {
			return err
		}
	}
	if copyfrom != nil {
		if err := ed.writeAttr(" copyfrom-path", escape(copyfrom.Path)); err != nil {
			return err
		}
		if err := ed.writeRevAttr(" copyfrom-rev", copyfrom.Rev); err != nil {
			return err
		}
	}
	return nil
}

func (ed *updateEditor) writeAttr(prefix, value string) error {
	if _, err := ed.b.WriteString(prefix); err != nil {
		return err
	}
	if _, err := ed.b.WriteString(`="`); err != nil {
		return err
	}
	if _, err := ed.b.WriteString(value); err != nil {
		return err
	}
	return ed.b.WriteByte('"')
}

func (ed *updateEditor) writeRevAttr(prefix string, rev svn.Revnum) error {
	if _, err := ed.b.WriteString(prefix); err != nil {
		return err
	}
	if _, err := ed.b.WriteString(`="`); err != nil {
		return err
	}
	if err := ed.writeInt(int64(rev)); err != nil {
		return err
	}
	return ed.b.WriteByte('"')
}

// repositoryPath maps an edit path to the repository path it shows, following switches and links.
func (ed *updateEditor) repositoryPath(p string) string {
	for anchor := p; len(ed.links) > 0; {
		if link, ok := ed.links[anchor]; ok {
			rel := strings.TrimPrefix(strings.TrimPrefix(p, anchor), "/")
			return strings.TrimPrefix(path.Join("/", link, rel), "/")
		}
		if anchor == "" {
			break
		}
		if anchor = path.Dir(anchor); anchor == "." || anchor == "/" {
			anchor = ""
		}
	}
	return strings.TrimPrefix(path.Join("/", ed.dst, p), "/")
}

func (ed *updateEditor) open(p, kind string, n svn.Revnum, copyfrom *delta.CopySource) (*item, error) {
	i := &item{updateEditor: ed, tag: "open-" + kind, added: !n.IsValid()}
	if i.added {
		i.tag = "add-" + kind
	}
	if err := ed.writeOpenHeader(p, i.tag, i.added, n, copyfrom); err != nil {
		return nil, err
	}
	// reports/update.c:431-434: omit the root directory's checked-in URL when
	// an explicit update-target was requested.
	if p == "" && !i.added && ed.target != "" {
		return i, ed.b.WriteByte('>')
	}
	q := ed.q
	full := ed.repositoryPath(p)
	wantSHA1 := kind == "file"
	meta, e := ed.meta.NodeUpdateInfo(q.ctx, full, wantSHA1)
	created := meta.CreatedRev
	// util.c:197-230: an update anchor can itself have been deleted.
	if code, _ := svn.ErrorCode(e); p == "" && code == svn.ErrFSNotFound {
		created = ed.rev
	} else if e != nil {
		return nil, e
	}
	escapedFull := escape(uri(full))
	if err := i.writeOpenTail(meta.SHA1, wantSHA1, created, escapedFull); err != nil {
		return nil, err
	}
	stub := specialStubVer
	if q.kind == resourceKindMe && q.v2 {
		stub = specialStubRvr
	}
	if err := ed.writeCheckedIn(stub, created, escapedFull); err != nil {
		return nil, err
	}
	return i, nil
}

func (i *item) writeOpenTail(sha1 *svn.Checksum, wantSHA1 bool, created svn.Revnum, escapedFull string) error {
	if !wantSHA1 {
		if i.added {
			return i.writeBCURL(created, escapedFull)
		}
		return nil
	}
	if sha1 != nil {
		i.shaHex = sha1.Hex()
	}
	if !i.added || i.shaHex == "" {
		return nil
	}
	return i.writeAttr(" sha1-checksum", i.shaHex)
}

func (ed *updateEditor) writeSpecialURL(stub string, created svn.Revnum, escapedFull string) error {
	if _, err := ed.b.WriteString(ed.escapedRoot); err != nil {
		return err
	}
	if _, err := ed.b.WriteString("/!svn/"); err != nil {
		return err
	}
	if _, err := ed.b.WriteString(stub); err != nil {
		return err
	}
	if err := ed.b.WriteByte('/'); err != nil {
		return err
	}
	if err := ed.writeInt(int64(created)); err != nil {
		return err
	}
	if err := ed.b.WriteByte('/'); err != nil {
		return err
	}
	_, err := ed.b.WriteString(escapedFull)
	return err
}

func (ed *updateEditor) writeBCURL(created svn.Revnum, escapedFull string) error {
	if _, err := ed.b.WriteString(` bc-url="`); err != nil {
		return err
	}
	if err := ed.writeSpecialURL(specialStubBC, created, escapedFull); err != nil {
		return err
	}
	return ed.b.WriteByte('"')
}

func (ed *updateEditor) writeCheckedIn(stub string, created svn.Revnum, escapedFull string) error {
	if _, err := ed.b.WriteString("><D:checked-in><D:href>"); err != nil {
		return err
	}
	if err := ed.writeSpecialURL(stub, created, escapedFull); err != nil {
		return err
	}
	_, err := ed.b.WriteString("</D:href></D:checked-in>")
	return err
}

func (i *item) ChangeProp(_ context.Context, k string, v []byte) error {
	if !i.added || i.inline || v == nil {
		return prop(i.b, "set-prop", k, v)
	}
	return nil
}

func (d directory) DeleteEntry(_ context.Context, p string, n svn.Revnum) error {
	_, err := fmt.Fprintf(d.b, `<S:delete-entry name="%s" rev="%d"/>`, escape(path.Base(p)), n)
	return err
}

func (d directory) AbsentDirectory(_ context.Context, p string) error {
	_, err := fmt.Fprintf(d.b, `<S:absent-directory name="%s"/>`, escape(path.Base(p)))
	return err
}

func (d directory) AbsentFile(_ context.Context, p string) error {
	_, err := fmt.Fprintf(d.b, `<S:absent-file name="%s"/>`, escape(path.Base(p)))
	return err
}

func (d directory) AddDirectory(_ context.Context, p string, c *delta.CopySource) (delta.DirEditor, error) {
	i, e := d.open(p, "directory", -1, c)
	return directory{i}, e
}

func (d directory) OpenDirectory(_ context.Context, p string, n svn.Revnum) (delta.DirEditor, error) {
	i, e := d.open(p, "directory", n, nil)
	return directory{i}, e
}

func (d directory) AddFile(_ context.Context, p string, c *delta.CopySource) (delta.FileEditor, error) {
	i, e := d.open(p, "file", -1, c)
	return file{i}, e
}

func (d directory) OpenFile(_ context.Context, p string, n svn.Revnum) (delta.FileEditor, error) {
	i, e := d.open(p, "file", n, nil)
	return file{i}, e
}

func (d directory) Close(context.Context) error {
	if _, err := d.b.WriteString("</S:"); err != nil {
		return err
	}
	if _, err := d.b.WriteString(d.tag); err != nil {
		return err
	}
	return d.b.WriteByte('>')
}

func (f file) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	f.changed = true
	if base != nil {
		f.baseHex = base.Hex()
	}
	if !f.bulk {
		return nil, nil
	}
	if _, err := f.b.WriteString("<S:txdelta"); err != nil {
		return nil, err
	}
	if f.baseHex != "" {
		if err := f.writeAttr(" base-checksum", f.baseHex); err != nil {
			return nil, err
		}
	}
	if err := f.b.WriteByte('>'); err != nil {
		return nil, err
	}
	return textDelta(ctx, f.b, f.q.diffVersion(), updateTxDeltaEnd), nil
}

func textDelta(ctx context.Context, b *bufio.Writer, version int, end string) delta.WindowHandler {
	if b == nil {
		return nil
	}
	enc := base64.NewEncoder(base64.StdEncoding, b)
	w := delta.NewSvndiffWriter(enc, version, zlib.DefaultCompression)
	return delta.WindowHandlerFunc(func(win *delta.Window) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if win != nil {
			return w.Window(win)
		}
		if e := w.Close(); e != nil {
			return e
		}
		if e := enc.Close(); e != nil {
			return e
		}
		_, e := b.WriteString(end)
		return e
	})
}

func (f file) Close(_ context.Context, sum *svn.Checksum) error {
	if !f.bulk && !f.added && f.changed {
		if err := f.writeFetchFile(); err != nil {
			return err
		}
	}
	if sum != nil {
		if err := f.writeFileMD5Prop(sum.Hex()); err != nil {
			return err
		}
	}
	if _, err := f.b.WriteString("</S:"); err != nil {
		return err
	}
	if _, err := f.b.WriteString(f.tag); err != nil {
		return err
	}
	return f.b.WriteByte('>')
}

func (f file) writeFetchFile() error {
	if _, err := f.b.WriteString("<S:fetch-file"); err != nil {
		return err
	}
	if f.baseHex != "" {
		if err := f.writeAttr(" base-checksum", f.baseHex); err != nil {
			return err
		}
	}
	if f.shaHex != "" {
		if err := f.writeAttr(" sha1-checksum", f.shaHex); err != nil {
			return err
		}
	}
	_, err := f.b.WriteString(davEmptyTagClose)
	return err
}

func (f file) writeFileMD5Prop(md5Hex string) error {
	if _, err := f.b.WriteString("<S:prop><V:md5-checksum>"); err != nil {
		return err
	}
	if _, err := f.b.WriteString(md5Hex); err != nil {
		return err
	}
	_, err := f.b.WriteString("</V:md5-checksum></S:prop>")
	return err
}
