package dav

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

// mod_dav_svn/reports/replay.c:435-555. ReplayRange sends one REPORT per revision.
func (q *request) replay(b *bufio.Writer, x *report) error {
	rev, e := q.replayRevision(x)
	if e != nil {
		return e
	}
	low := x.rev("low-water-mark")
	if !low.IsValid() {
		return davError{http.StatusBadRequest, "Request was missing the low-water-mark argument"}
	}
	send := strings.TrimSpace(x.get("send-deltas"))
	if x.has("send-deltas") && send != "0" && send != "1" {
		return malformedElement("send-deltas")
	}
	base := q.name
	if x.has("include-path") {
		base = strings.TrimPrefix(x.get("include-path"), "/")
		if !valid(base) || strings.HasPrefix(base, "/") {
			return svn.ErrIncorrectParams
		}
	}
	if base != "" {
		if err := q.Reparent(q.ctx, q.URL()+"/"+uri(base)); err != nil {
			return err
		}
	}
	q.rev = rev
	if _, err := b.WriteString(declaration + `<S:editor-report xmlns:S="` + davxml.SVN + `">`); err != nil {
		return fmt.Errorf("write replay report header: %w", err)
	}
	if err := q.Replay(q.ctx, rev, low, send != "0", replayEditor{b, q.diffVersion()}); err != nil {
		return err
	}
	_, err := b.WriteString("</S:editor-report>")
	return err
}

func (q *request) replayRevision(x *report) (svn.Revnum, error) {
	rev := x.rev("revision")
	if q.kind == "rev" || q.kind == "bln" {
		if x.has("revision") {
			return rev, malformedElement("revision")
		}
		rev = q.rev
	} else if len(x.values["revision"]) > 1 {
		return rev, malformedElement("revision")
	}
	if !rev.IsValid() {
		return rev, davError{http.StatusBadRequest, "Request was missing the revision argument"}
	}
	return rev, nil
}

func malformedElement(k string) error {
	return davError{http.StatusBadRequest, "The request's '" + k + "' element is malformed; there is a problem with the client."}
}

// replay.c:97-364 emits a flat command stream with repository-relative paths.
type replayEditor struct {
	b       *bufio.Writer
	version int
}
type replayFile struct{ replayEditor }

func (e replayEditor) SetTargetRevision(_ context.Context, n svn.Revnum) error {
	_, err := fmt.Fprintf(e.b, `<S:target-revision rev="%d"/>`, n)
	return err
}

func (e replayEditor) OpenRoot(_ context.Context, n svn.Revnum) (delta.DirEditor, error) {
	_, err := fmt.Fprintf(e.b, `<S:open-root rev="%d"/>`, n)
	return e, err
}
func (replayEditor) CloseEdit(context.Context) error { return nil }
func (replayEditor) AbortEdit(context.Context) error { return nil }
func (e replayEditor) open(tag, p string, n svn.Revnum) error {
	_, err := fmt.Fprintf(e.b, `<S:%s name="%s" rev="%d"/>`, tag, escape(p), n)
	return err
}

func (e replayEditor) add(kind, p string, c *delta.CopySource) error {
	if _, err := fmt.Fprintf(e.b, `<S:add-%s name="%s"`, kind, escape(p)); err != nil {
		return err
	}
	if c != nil {
		if _, err := fmt.Fprintf(e.b, ` copyfrom-path="%s" copyfrom-rev="%d"`, escape(c.Path), c.Rev); err != nil {
			return err
		}
	}
	_, err := e.b.WriteString("/>")
	return err
}

func (e replayEditor) DeleteEntry(_ context.Context, p string, n svn.Revnum) error {
	return e.open("delete-entry", p, n)
}

func (e replayEditor) OpenDirectory(_ context.Context, p string, n svn.Revnum) (delta.DirEditor, error) {
	return e, e.open("open-directory", p, n)
}

func (e replayEditor) AddDirectory(_ context.Context, p string, c *delta.CopySource) (delta.DirEditor, error) {
	return e, e.add("directory", p, c)
}

func (e replayEditor) OpenFile(_ context.Context, p string, n svn.Revnum) (delta.FileEditor, error) {
	return replayFile{e}, e.open("open-file", p, n)
}

func (e replayEditor) AddFile(_ context.Context, p string, c *delta.CopySource) (delta.FileEditor, error) {
	return replayFile{e}, e.add("file", p, c)
}
func (replayEditor) AbsentDirectory(context.Context, string) error { return nil }
func (replayEditor) AbsentFile(context.Context, string) error      { return nil }
func (e replayEditor) prop(kind, k string, v []byte) error {
	if v == nil {
		if _, err := fmt.Fprintf(e.b, `<S:change-%s-prop name="%s" del="true"/>`, kind, escape(k)); err != nil {
			return fmt.Errorf("write replay property deletion: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(e.b, `<S:change-%s-prop name="%s">`, kind, escape(k)); err != nil {
		return fmt.Errorf("write replay property header: %w", err)
	}
	const (
		rawLineBytes     = 57 // libsvn_subr/base64.c:39-47: 76 encoded columns.
		encodedLineBytes = 76
	)
	var line [encodedLineBytes]byte
	for len(v) > 0 {
		n := min(len(v), rawLineBytes)
		encLen := base64.StdEncoding.EncodedLen(n)
		base64.StdEncoding.Encode(line[:encLen], v[:n])
		if _, err := e.b.Write(line[:encLen]); err != nil {
			return fmt.Errorf("write replay property value: %w", err)
		}
		if err := e.b.WriteByte('\n'); err != nil {
			return fmt.Errorf("write replay property newline: %w", err)
		}
		v = v[n:]
	}
	_, err := fmt.Fprintf(e.b, "</S:change-%s-prop>", kind)
	return err
}

func (e replayEditor) ChangeProp(_ context.Context, k string, v []byte) error {
	return e.prop("dir", k, v)
}

func (e replayFile) ChangeProp(_ context.Context, k string, v []byte) error {
	return e.prop("file", k, v)
}

func replayChecksumAttr(sum *svn.Checksum) string {
	if sum == nil {
		return ""
	}
	return ` checksum="` + sum.Hex() + `"`
}

func (e replayFile) ApplyTextDelta(_ context.Context, sum *svn.Checksum) (delta.WindowHandler, error) {
	if _, err := e.b.WriteString("<S:apply-textdelta" + replayChecksumAttr(sum) + ">"); err != nil {
		return nil, fmt.Errorf("write replay apply-textdelta: %w", err)
	}
	return textDelta(e.b, e.version, "</S:apply-textdelta>"), nil
}

func (e replayFile) Close(_ context.Context, sum *svn.Checksum) error {
	if _, err := e.b.WriteString("<S:close-file" + replayChecksumAttr(sum) + "/>"); err != nil {
		return fmt.Errorf("write replay close-file: %w", err)
	}
	return nil
}

func (e replayEditor) Close(context.Context) error {
	_, err := e.b.WriteString("<S:close-directory/>")
	return err
}
