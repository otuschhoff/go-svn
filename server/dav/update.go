package dav

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

// reports/update.c drives a repository reporter with an XML delta editor.
func (q *request) update(b *bufio.Writer, x *report) error {
	src, e := q.relative(x.get("src-path"))
	if e != nil || !x.has("src-path") {
		return svn.ErrIncorrectParams
	}
	base := q.URL()
	ctx := q.ctx
	if e = q.Reparent(ctx, base+"/"+uri(src)); e != nil {
		return e
	}
	d, e := depth(x.get("depth"))
	if e != nil {
		return e
	}
	if !x.has("depth") && x.get("recursive") == "no" {
		d = svn.DepthFiles
	}
	target := x.get("update-target")
	rev := x.rev("target-revision")
	if !rev.IsValid() {
		rev = q.youngest
	}
	ed := &updateEditor{q: q, b: b, rev: rev, src: src, target: target, bulk: x.SendAll == "true", inline: x.SendAll == "true" || x.get("include-props") == "yes"}
	if e = ed.writeHeader(); e != nil {
		return e
	}
	rp, e := ed.beginReport(ctx, x, base, d)
	if e != nil {
		return e
	}
	defer func() { _ = rp.AbortReport(context.WithoutCancel(ctx)) }()
	// BeginReport captured the source. Checked-in URLs refer to repository paths.
	if e = q.Reparent(ctx, base); e != nil {
		return e
	}
	if e = ed.readReport(ctx, rp, base, x.Items); e != nil {
		return e
	}
	if !x.has("entry") {
		return svn.ErrIncorrectParams
	}
	if e = rp.FinishReport(ctx); e != nil {
		return e
	}
	if _, err := b.WriteString("</S:update-report>\n"); err != nil {
		return fmt.Errorf("write update report footer: %w", err)
	}
	return nil
}

func (ed *updateEditor) writeHeader() error {
	const header = declaration + `<S:update-report xmlns:S="` + davxml.SVN + `" xmlns:D="` + davxml.DAV + `" xmlns:V="` + davxml.DAVSVN + `"`
	var attrs string
	if ed.bulk {
		attrs += ` send-all="true"`
	}
	if ed.inline {
		attrs += ` inline-props="true"`
	}
	if _, err := ed.b.WriteString(header + attrs + ">"); err != nil {
		return fmt.Errorf("write update report header: %w", err)
	}
	return nil
}

// beginReport selects the operation that the request arguments describe.
func (ed *updateEditor) beginReport(ctx context.Context, x *report, base string, d svn.Depth) (ra.Reporter, error) {
	q := ed.q
	copyfrom, ignore := x.get("send-copyfrom-args") == "yes", x.get("ignore-ancestry") == "yes"
	if !x.has("dst-path") {
		if !ed.bulk && !copyfrom && !ignore {
			return q.DoStatus(ctx, ed.target, ed.rev, d, ed)
		}
		return q.DoUpdate(ctx, ed.rev, ed.target, d, copyfrom, ignore, ed)
	}
	var e error
	ed.dst, e = q.relative(x.get("dst-path"))
	if e != nil {
		return nil, e
	}
	ed.switched = true
	dst := base + "/" + uri(ed.dst)
	if copyfrom {
		return q.DoSwitch(ctx, ed.rev, ed.target, d, dst, true, ignore, ed)
	}
	return q.DoDiff(ctx, ed.rev, ed.target, d, ignore, ed.bulk && x.get("text-deltas") != "no", dst, ed)
}

// readReport passes the working copy state described by the request to rp.
func (ed *updateEditor) readReport(ctx context.Context, rp ra.Reporter, base string, items []element) error {
	for _, i := range items {
		if i.XMLName.Space != davxml.SVN {
			continue
		}
		var e error
		switch i.XMLName.Local {
		case "missing":
			e = rp.DeletePath(ctx, i.Text)
		case "entry":
			e = ed.reportEntry(ctx, rp, base, i)
		}
		if e != nil {
			return e
		}
	}
	return nil
}

func (ed *updateEditor) reportEntry(ctx context.Context, rp ra.Reporter, base string, i element) error {
	n, err := revision(i.attr("rev"))
	if err != nil {
		return err
	}
	dep, err := depth(i.attr("depth"))
	if err != nil {
		return err
	}
	empty, token := i.attr("start-empty") == "true", i.attr("lock-token")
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
	if !ed.switched {
		if ed.links == nil {
			ed.links = map[string]string{}
		}
		ed.links[i.Text] = strings.TrimPrefix(link, "/")
	}
	return rp.LinkPath(ctx, i.Text, base+uri(link), n, dep, empty, token)
}

type updateEditor struct {
	q                      *request
	b                      *bufio.Writer
	src, dst, target       string
	rev                    svn.Revnum
	bulk, inline, switched bool
	links                  map[string]string
}
type item struct {
	*updateEditor
	tag, sha, base string
	added, changed bool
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

func (ed *updateEditor) writeOpenHeader(p, tag string, added bool, n svn.Revnum, copyfrom *delta.CopySource) error {
	if _, err := fmt.Fprintf(ed.b, "<S:%s", tag); err != nil {
		return err
	}
	if p != "" {
		if _, err := fmt.Fprintf(ed.b, ` name="%s"`, escape(path.Base(p))); err != nil {
			return err
		}
	}
	if !added {
		if _, err := fmt.Fprintf(ed.b, ` rev="%d"`, n); err != nil {
			return err
		}
	}
	if copyfrom != nil {
		if _, err := fmt.Fprintf(ed.b, ` copyfrom-path="%s" copyfrom-rev="%d"`, escape(copyfrom.Path), copyfrom.Rev); err != nil {
			return err
		}
	}
	return nil
}

// repositoryPath maps an edit path to the repository path it shows, following switches and links.
func (ed *updateEditor) repositoryPath(p string) string {
	full := path.Join(ed.src, p)
	if ed.switched && (ed.target == "" || p == ed.target || strings.HasPrefix(p, ed.target+"/")) {
		full = path.Join(ed.dst, strings.TrimPrefix(p, ed.target))
	}
	if ed.switched && ed.target != "" && p == "" {
		full = path.Dir(ed.dst)
	}
	for anchor := p; len(ed.links) > 0; anchor = path.Dir(anchor) {
		if link, ok := ed.links[anchor]; ok {
			full = path.Join(link, strings.TrimPrefix(p, anchor))
			break
		}
		if anchor == "" || anchor == "." || anchor == "/" {
			break
		}
	}
	if full == "." {
		return ""
	}
	return full
}

func (ed *updateEditor) open(p, kind string, n svn.Revnum, copyfrom *delta.CopySource) (*item, error) {
	q := ed.q
	full := ed.repositoryPath(p)
	i := &item{updateEditor: ed, tag: "open-" + kind, added: !n.IsValid()}
	if i.added {
		i.tag = "add-" + kind
	}
	if err := ed.writeOpenHeader(p, i.tag, i.added, n, copyfrom); err != nil {
		return nil, err
	}
	_, created, e := q.NodeMetadata(q.ctx, full, ed.rev)
	// util.c:197-230: an update anchor can itself have been deleted.
	if code, _ := svn.ErrorCode(e); p == "" && code == svn.ErrFSNotFound {
		created = ed.rev
	} else if e != nil {
		return nil, e
	}
	if kind == "file" {
		if e = i.readChecksum(full); e != nil {
			return nil, e
		}
	} else if i.added {
		if _, err := fmt.Fprintf(ed.b, ` bc-url="%s/!svn/bc/%d/%s"`, escape(q.root), created, escape(uri(full))); err != nil {
			return nil, err
		}
	}
	stub := "ver"
	if q.kind == "me" && q.v2 {
		stub = "rvr"
	}
	if _, err := fmt.Fprintf(ed.b, "><D:checked-in>%s</D:checked-in>", href(fmt.Sprintf("%s/!svn/%s/%d/%s", q.root, stub, created, uri(full)))); err != nil {
		return nil, err
	}
	return i, nil
}

// readChecksum records the checksum of a file and adds it to the open tag of an added one.
func (i *item) readChecksum(full string) error {
	sum, e := i.q.FileChecksum(i.q.ctx, full, i.rev, svn.ChecksumSHA1)
	if e != nil {
		return e
	}
	if sum != nil {
		i.sha = ` sha1-checksum="` + sum.Hex() + `"`
	}
	if i.added {
		if _, err := i.b.WriteString(i.sha); err != nil {
			return fmt.Errorf("write update file checksum: %w", err)
		}
	}
	return nil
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
	_, err := fmt.Fprintf(d.b, "</S:%s>", d.tag)
	return err
}

func (f file) ApplyTextDelta(_ context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	f.changed = true
	if base != nil {
		f.base = ` base-checksum="` + base.Hex() + `"`
	}
	if !f.bulk {
		return nil, nil
	}
	if _, err := fmt.Fprintf(f.b, "<S:txdelta%s>", f.base); err != nil {
		return nil, fmt.Errorf("write update txdelta: %w", err)
	}
	return textDelta(f.b, f.q.diffVersion(), "</S:txdelta>"), nil
}

func textDelta(b *bufio.Writer, version int, end string) delta.WindowHandler {
	enc := base64.NewEncoder(base64.StdEncoding, b)
	w := delta.NewSvndiffWriter(enc, version, -1)
	return delta.WindowHandlerFunc(func(win *delta.Window) error {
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
		if _, err := fmt.Fprintf(f.b, "<S:fetch-file%s%s/>", f.base, f.sha); err != nil {
			return err
		}
	}
	if sum != nil {
		if _, err := fmt.Fprintf(f.b, "<S:prop><V:md5-checksum>%s</V:md5-checksum></S:prop>", sum.Hex()); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(f.b, "</S:%s>", f.tag)
	return err
}
