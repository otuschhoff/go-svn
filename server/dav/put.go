package dav

import (
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"os"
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
		h := md5.New()
		if kind == svn.NodeFile {
			if e := q.tree.FileContents(q.ctx, p, io.MultiWriter(&sourceBuf, h)); e != nil {
				return fmt.Errorf("read base file %s: %w", p, e)
			}
		}
		if e := checkMD5(p, "Base checksum mismatch on", base, fmt.Sprintf("%x", h.Sum(nil))); e != nil {
			return e
		}
		var e error
		source, e = sourceBuf.Reader()
		if e != nil {
			return fmt.Errorf("open base buffer: %w", e)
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
	return q.installPut(p, kind, reader, sum)
}

func (q *request) installPut(p string, kind svn.NodeKind, reader io.Reader, sum string) error {
	if kind == svn.NodeNone {
		if err := q.tree.MakeFile(q.ctx, p); err != nil {
			return fmt.Errorf("make file %s: %w", p, err)
		}
	}
	if err := q.tree.ApplyText(q.ctx, p, reader); err != nil {
		return fmt.Errorf("apply text %s: %w", p, err)
	}
	// libsvn_fs_fs/dag.c:1085-1110 verifies the result after finalizing the edit.
	if err := checkMD5(p, "Checksum mismatch for", q.r.Header.Get("X-SVN-Result-Fulltext-MD5"), sum); err != nil {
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

func (q *request) stagePutBase(f *os.File, p string, kind svn.NodeKind, base string) error {
	h := md5.New()
	if kind == svn.NodeFile {
		if e := q.tree.FileContents(q.ctx, p, io.MultiWriter(f, h)); e != nil {
			return fmt.Errorf("read base file %s: %w", p, e)
		}
	}
	return checkMD5(p, "Base checksum mismatch on", base, fmt.Sprintf("%x", h.Sum(nil)))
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
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func checkMD5(p, which, want, got string) error {
	if want == "" || strings.EqualFold(want, got) {
		return nil
	}
	if _, e := svn.ParseChecksumHex(svn.ChecksumMD5, want); e != nil {
		return svn.ErrIncorrectParams
	}
	return &svn.Error{Code: svn.ErrChecksumMismatch, Message: fmt.Sprintf("%s '%s':\n   expected:  %s\n     actual:  %s\n", which, p, want, got)}
}
