package dav

import (
	"bytes"
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

// spillBuffer stages small PUT payloads in pooled memory and spills to a temp
// file only when they exceed maxInMemPutBytes.
type spillBuffer struct {
	buf  *[]byte
	file *os.File
}

func (s *spillBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.file != nil {
		n, err := s.file.Write(p)
		if err != nil {
			return n, fmt.Errorf("write spilled put: %w", err)
		}
		return n, nil
	}
	curLen := 0
	if s.buf != nil {
		curLen = len(*s.buf)
	}
	if curLen+len(p) <= maxInMemPutBytes {
		if s.buf == nil {
			s.buf = acquirePutBuffer()
		}
		b := *s.buf
		if len(b)+len(p) > cap(b) {
			nextCap := min(max(2*cap(b), len(b)+len(p), minPooledPutBytes), maxInMemPutBytes)
			grown := make([]byte, len(b), nextCap)
			copy(grown, b)
			b = grown
		}
		b = append(b, p...)
		*s.buf = b
		return len(p), nil
	}
	return s.spillAndWrite(p)
}

func (s *spillBuffer) spillAndWrite(p []byte) (int, error) {
	f, err := os.CreateTemp("", "dav-put-")
	if err != nil {
		return 0, fmt.Errorf("create put temp file: %w", err)
	}
	s.file = f
	if s.buf != nil {
		_, writeErr := f.Write(*s.buf)
		releasePutBuffer(s.buf)
		s.buf = nil
		if writeErr != nil {
			return 0, fmt.Errorf("spill put buffer: %w", writeErr)
		}
	}
	n, err := f.Write(p)
	if err != nil {
		return n, fmt.Errorf("write spilled put: %w", err)
	}
	return n, nil
}

func (s *spillBuffer) reader() (io.Reader, error) {
	if s.file == nil {
		if s.buf == nil {
			return bytes.NewReader(nil), nil
		}
		return bytes.NewReader(*s.buf), nil
	}
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek put temp file: %w", err)
	}
	return s.file, nil
}

func (s *spillBuffer) close() {
	if s.buf != nil {
		releasePutBuffer(s.buf)
		s.buf = nil
	}
	if s.file != nil {
		name := s.file.Name()
		_ = s.file.Close()
		_ = os.Remove(name)
		s.file = nil
	}
}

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
		f, e := os.CreateTemp("", "dav-source-")
		if e != nil {
			return fmt.Errorf("create base temp file: %w", e)
		}
		defer func() {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}()
		source = f
		h := md5.New()
		if kind == svn.NodeFile {
			if e = q.tree.FileContents(q.ctx, p, io.MultiWriter(f, h)); e != nil {
				return fmt.Errorf("read base file %s: %w", p, e)
			}
		}
		if e = checkMD5(p, "Base checksum mismatch on", base, fmt.Sprintf("%x", h.Sum(nil))); e != nil {
			return e
		}
	}
	var out spillBuffer
	defer out.close()
	sum, err := stagePutPayload(q.r.Body, diff, source, &out)
	if err != nil {
		return err
	}
	reader, err := out.reader()
	if err != nil {
		return err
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
	return svn.NewError(svn.ErrChecksumMismatch, fmt.Sprintf("%s '%s':\n   expected:  %s\n     actual:  %s\n", which, p, want, got))
}
