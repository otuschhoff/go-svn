package dav

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

// repos.c:2935-3025,3047-3086. Stage the fulltext before editing the
// transaction so a truncated request cannot install partial data.
func (q *request) put(p string, kind svn.NodeKind) error {
	if kind == svn.NodeDir {
		q.w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
	diff := q.r.Header.Get("Content-Type") == davxml.Svndiff
	base := q.r.Header.Get("X-SVN-Base-Fulltext-MD5")
	var source io.ReadSeeker
	if diff || base != "" {
		sourceBuf := spillbuf.Buffer{Pattern: "dav-source-*"}
		defer func() { _ = sourceBuf.Close() }()
		var e error
		if source, e = q.readBase(&sourceBuf, p, kind, base); e != nil {
			return e
		}
	}
	out := spillbuf.Buffer{Pattern: "dav-put-*"}
	defer func() { _ = out.Close() }()
	sum, err := stagePutPayload(q.r.Body, diff, source, &out)
	if err != nil {
		return err
	}
	reader, err := out.Reader()
	if err != nil {
		return fmt.Errorf("open staged put buffer: %w", err)
	}
	if kind == svn.NodeNone {
		if err = q.tree.MakeFile(q.ctx, p); err != nil {
			return fmt.Errorf("make file %s: %w", p, err)
		}
	}
	if err = q.tree.ApplyText(q.ctx, p, reader); err != nil {
		return fmt.Errorf("apply text %s: %w", p, err)
	}
	// libsvn_fs_fs/dag.c:1085-1110 verifies the result after finalizing the edit.
	if err = checkMD5(p, "Checksum mismatch for", q.r.Header.Get("X-SVN-Result-Fulltext-MD5"), sum); err != nil {
		return err
	}
	q.w.Header().Set("X-SVN-Result-Fulltext-MD5", sum)
	if kind == svn.NodeNone {
		q.created()
	} else {
		q.w.WriteHeader(http.StatusNoContent)
	}
	return nil
}

// readBase stages the current text of p and checks it against the client's base checksum.
func (q *request) readBase(buf *spillbuf.Buffer, p string, kind svn.NodeKind, checksum string) (io.ReadSeeker, error) {
	h := md5.New()
	if kind == svn.NodeFile {
		if e := q.tree.FileContents(q.ctx, p, io.MultiWriter(buf, h)); e != nil {
			return nil, fmt.Errorf("read base file %s: %w", p, e)
		}
	}
	var mdSum [md5.Size]byte
	if e := checkMD5(p, "Base checksum mismatch on", checksum, hex.EncodeToString(h.Sum(mdSum[:0]))); e != nil {
		return nil, e
	}
	source, e := buf.Reader()
	if e != nil {
		return nil, fmt.Errorf("open base buffer: %w", e)
	}
	return source, nil
}

func stagePutPayload(body io.Reader, diff bool, source io.ReadSeeker, out io.Writer) (string, error) {
	if diff {
		windows, err := delta.NewSvndiffReader(body)
		if err != nil {
			return "", fmt.Errorf("read svndiff header: %w", err)
		}
		digest, err := delta.Apply(source, out, windows, nil)
		if err != nil {
			return "", fmt.Errorf("apply svndiff: %w", err)
		}
		return digest.Hex(), nil
	}
	h := md5.New()
	if _, err := io.Copy(io.MultiWriter(out, h), body); err != nil {
		return "", fmt.Errorf("stage put body: %w", err)
	}
	var mdSum [md5.Size]byte
	return hex.EncodeToString(h.Sum(mdSum[:0])), nil
}

func checkMD5(p, which, want, got string) error {
	if want == "" || strings.EqualFold(want, got) {
		return nil
	}
	if _, e := svn.ParseChecksumHex(svn.ChecksumMD5, want); e != nil {
		return svn.ErrIncorrectParams
	}
	return svn.NewError(svn.ErrChecksumMismatch, fmt.Sprintf("%s '%s':\n   expected:  %s\n     actual:  %s\n", which, p, want, got))
}
