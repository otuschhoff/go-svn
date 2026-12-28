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

const (
	resourceKindBln = "bln"

	replayHeader            = declaration + `<S:editor-report xmlns:S="` + davxml.SVN + `">`
	replayFooter            = "</S:editor-report>"
	replayApplyTextDeltaEnd = "</S:apply-textdelta>"
	replayChecksumAttrOpen  = ` checksum="`

	replayBase64RawLineBytes     = 57 // libsvn_subr/base64.c:39-47: 76 encoded columns.
	replayBase64EncodedLineBytes = 76
)

// mod_dav_svn/reports/replay.c:435-555. ReplayRange sends one REPORT per revision.
func (q *request) replay(b *bufio.Writer, x *report) error {
	rev, e := q.replayRevision(x)
	if e != nil {
		return e
	}
	low := x.rev(reportElemLowWaterMark)
	if !low.IsValid() {
		return davError{http.StatusBadRequest, "Request was missing the low-water-mark argument"}
	}
	send := strings.TrimSpace(x.get(reportElemSendDeltas))
	if x.has(reportElemSendDeltas) && send != reportValZero && send != reportValOne {
		return malformedElement(reportElemSendDeltas)
	}
	base := q.name
	if x.has(reportElemIncludePath) {
		base = strings.TrimPrefix(x.get(reportElemIncludePath), "/")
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
	if _, err := b.WriteString(replayHeader); err != nil {
		return err
	}
	if err := q.Replay(q.ctx, rev, low, send != reportValZero, replayEditor{b, q.diffVersion()}); err != nil {
		return err
	}
	_, err := b.WriteString(replayFooter)
	return err
}

func (q *request) replayRevision(x *report) (svn.Revnum, error) {
	rev := x.rev(reportElemRevision)
	if q.kind == resourceKindRev || q.kind == resourceKindBln {
		if x.has(reportElemRevision) {
			return rev, malformedElement(reportElemRevision)
		}
		rev = q.rev
	} else if len(x.values[reportElemRevision]) > 1 {
		return rev, malformedElement(reportElemRevision)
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
	_, err := e.b.WriteString(davEmptyTagClose)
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
func (e replayEditor) prop(ctx context.Context, kind, k string, v []byte) error {
	if v == nil {
		_, err := fmt.Fprintf(e.b, `<S:change-%s-prop name="%s" del="true"/>`, kind, escape(k))
		return err
	}
	if _, err := fmt.Fprintf(e.b, `<S:change-%s-prop name="%s">`, kind, escape(k)); err != nil {
		return err
	}
	var line [replayBase64EncodedLineBytes]byte
	for len(v) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(v), replayBase64RawLineBytes)
		encLen := base64.StdEncoding.EncodedLen(n)
		base64.StdEncoding.Encode(line[:encLen], v[:n])
		if _, err := e.b.Write(line[:encLen]); err != nil {
			return err
		}
		if err := e.b.WriteByte('\n'); err != nil {
			return err
		}
		v = v[n:]
	}
	_, err := fmt.Fprintf(e.b, "</S:change-%s-prop>", kind)
	return err
}

func (e replayEditor) ChangeProp(ctx context.Context, k string, v []byte) error {
	return e.prop(ctx, "dir", k, v)
}

func (e replayFile) ChangeProp(ctx context.Context, k string, v []byte) error {
	return e.prop(ctx, "file", k, v)
}

func writeReplayChecksumAttr(b *bufio.Writer, sum *svn.Checksum) error {
	if sum == nil {
		return nil
	}
	if _, err := b.WriteString(replayChecksumAttrOpen); err != nil {
		return err
	}
	if _, err := b.WriteString(sum.Hex()); err != nil {
		return err
	}
	return b.WriteByte('"')
}

func (e replayFile) ApplyTextDelta(ctx context.Context, sum *svn.Checksum) (delta.WindowHandler, error) {
	if _, err := e.b.WriteString("<S:apply-textdelta"); err != nil {
		return nil, err
	}
	if err := writeReplayChecksumAttr(e.b, sum); err != nil {
		return nil, err
	}
	if err := e.b.WriteByte('>'); err != nil {
		return nil, err
	}
	return textDelta(ctx, e.b, e.version, replayApplyTextDeltaEnd), nil
}

func (e replayFile) Close(_ context.Context, sum *svn.Checksum) error {
	if _, err := e.b.WriteString("<S:close-file"); err != nil {
		return err
	}
	if err := writeReplayChecksumAttr(e.b, sum); err != nil {
		return err
	}
	_, err := e.b.WriteString(davEmptyTagClose)
	return err
}

func (e replayEditor) Close(context.Context) error {
	_, err := e.b.WriteString("<S:close-directory/>")
	return err
}
