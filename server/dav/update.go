package dav

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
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
		return errctx.Wrap("reparent update session", e)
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
	rp, e := ed.beginReport(x, base, d)
	if e != nil {
		return e
	}
	defer func() { _ = rp.AbortReport(ctx) }()
	// BeginReport captured the source. Checked-in URLs refer to repository paths.
	if e = q.Reparent(ctx, base); e != nil {
		return errctx.Wrap("restore update session root", e)
	}
	if e = ed.reportPaths(rp, x, base); e != nil {
		return e
	}
	if e = rp.FinishReport(ctx); e != nil {
		return errctx.Wrap("finish update report", e)
	}
	if _, err := b.WriteString("</S:update-report>\n"); err != nil {
		return fmt.Errorf("write update report footer: %w", err)
	}
	return nil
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

func (ed *updateEditor) beginReport(x *report, base string, d svn.Depth) (ra.Reporter, error) {
	const header = declaration + `<S:update-report xmlns:S="` + davxml.SVN + `" xmlns:D="` + davxml.DAV + `" xmlns:V="` + davxml.DAVSVN + `"`
	var attrs string
	if ed.bulk {
		attrs += ` send-all="true"`
	}
	if ed.inline {
		attrs += ` inline-props="true"`
	}
	if _, err := ed.b.WriteString(header + attrs + ">"); err != nil {
		return nil, fmt.Errorf("write update report header: %w", err)
	}
	copyfrom, ignore := x.get("send-copyfrom-args") == "yes", x.get("ignore-ancestry") == "yes"
	var rp ra.Reporter
	var e error
	q, ctx, rev, target := ed.q, ed.q.ctx, ed.rev, ed.target
	switch {
	case x.has("dst-path"):
		ed.dst, e = q.relative(x.get("dst-path"))
		if e != nil {
			return nil, e
		}
		ed.switched = true
		dst := base + "/" + uri(ed.dst)
		if copyfrom {
			rp, e = q.DoSwitch(ctx, rev, target, d, dst, true, ignore, ed)
		} else {
			rp, e = q.DoDiff(ctx, rev, target, d, ignore, ed.bulk && x.get("text-deltas") != "no", dst, ed)
		}
	case !ed.bulk && !copyfrom && !ignore:
		rp, e = q.DoStatus(ctx, target, rev, d, ed)
	default:
		rp, e = q.DoUpdate(ctx, rev, target, d, copyfrom, ignore, ed)
	}
	return rp, errctx.Wrap("begin update report", e)
}

func (ed *updateEditor) reportPaths(rp ra.Reporter, x *report, base string) error {
	for _, i := range x.Items {
		if i.XMLName.Space != davxml.SVN {
			continue
		}
		switch i.XMLName.Local {
		case "missing":
			if err := rp.DeletePath(ed.q.ctx, i.Text); err != nil {
				return errctx.Wrap("report missing path", err)
			}
		case "entry":
			if err := ed.reportEntry(rp, i, base); err != nil {
				return err
			}
		}
	}
	if !x.has("entry") {
		return svn.ErrIncorrectParams
	}
	return nil
}

func (ed *updateEditor) reportEntry(rp ra.Reporter, i element, base string) error {
	q := ed.q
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
		return errctx.Wrap("report update path", rp.SetPath(q.ctx, i.Text, n, dep, empty, token))
	}
	if strings.Contains(link, "://") {
		v, err := q.relative(link)
		if err != nil {
			return err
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
	return errctx.Wrap("report linked path", rp.LinkPath(q.ctx, i.Text, base+uri(link), n, dep, empty, token))
}

func (ed *updateEditor) SetTargetRevision(_ context.Context, n svn.Revnum) error {
	fmt.Fprintf(ed.b, `<S:target-revision rev="%d"/>`, n)
	return nil
}

func (ed *updateEditor) OpenRoot(_ context.Context, n svn.Revnum) (delta.DirEditor, error) {
	i, e := ed.open("", "directory", n, nil)
	return directory{i}, e
}
func (*updateEditor) CloseEdit(context.Context) error { return nil }
func (*updateEditor) AbortEdit(context.Context) error { return nil }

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
		full = ""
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
	fmt.Fprintf(ed.b, "<S:%s", i.tag)
	if p != "" {
		fmt.Fprintf(ed.b, ` name="%s"`, escape(path.Base(p)))
	}
	if !i.added {
		fmt.Fprintf(ed.b, ` rev="%d"`, n)
	}
	if copyfrom != nil {
		fmt.Fprintf(ed.b, ` copyfrom-path="%s" copyfrom-rev="%d"`, escape(copyfrom.Path), copyfrom.Rev)
	}
	_, created, e := q.NodeMetadata(q.ctx, full, ed.rev)
	// util.c:197-230: an update anchor can itself have been deleted.
	if code, _ := svn.ErrorCode(e); p == "" && code == svn.ErrFSNotFound {
		created = ed.rev
	} else if e != nil {
		return nil, errctx.Wrap("read update node metadata", e)
	}
	if kind == "file" {
		if err := i.fileChecksum(full); err != nil {
			return nil, err
		}
	} else if i.added {
		fmt.Fprintf(ed.b, ` bc-url="%s/!svn/bc/%d/%s"`, escape(q.root), created, escape(uri(full)))
	}
	stub := "ver"
	if q.kind == "me" && q.v2 {
		stub = "rvr"
	}
	fmt.Fprintf(ed.b, "><D:checked-in>%s</D:checked-in>", href(fmt.Sprintf("%s/!svn/%s/%d/%s", q.root, stub, created, uri(full))))
	return i, nil
}

func (i *item) fileChecksum(full string) error {
	sum, e := i.q.FileChecksum(i.q.ctx, full, i.rev, svn.ChecksumSHA1)
	if e != nil {
		return errctx.Wrap("read update file checksum", e)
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
	fmt.Fprintf(d.b, `<S:delete-entry name="%s" rev="%d"/>`, escape(path.Base(p)), n)
	return nil
}

func (d directory) AbsentDirectory(_ context.Context, p string) error {
	fmt.Fprintf(d.b, `<S:absent-directory name="%s"/>`, escape(path.Base(p)))
	return nil
}

func (d directory) AbsentFile(_ context.Context, p string) error {
	fmt.Fprintf(d.b, `<S:absent-file name="%s"/>`, escape(path.Base(p)))
	return nil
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
func (d directory) Close(context.Context) error { fmt.Fprintf(d.b, "</S:%s>", d.tag); return nil }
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
			return errctx.Wrap("close svndiff writer", e)
		}
		if e := enc.Close(); e != nil {
			return errctx.Wrap("close base64 delta encoder", e)
		}
		_, e := b.WriteString(end)
		return errctx.Wrap("write text delta footer", e)
	})
}

func (f file) Close(_ context.Context, sum *svn.Checksum) error {
	if !f.bulk && !f.added && f.changed {
		fmt.Fprintf(f.b, "<S:fetch-file%s%s/>", f.base, f.sha)
	}
	if sum != nil {
		fmt.Fprintf(f.b, "<S:prop><V:md5-checksum>%s</V:md5-checksum></S:prop>", sum.Hex())
	}
	fmt.Fprintf(f.b, "</S:%s>", f.tag)
	return nil
}
