package dav

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	httpHeaderContentType     = "Content-Type"
	headerSVNBaseMD5          = "X-SVN-Base-Fulltext-MD5"
	headerSVNResultMD5        = "X-SVN-Result-Fulltext-MD5"
	wildcardMD5Hex            = "00000000000000000000000000000000"
	spillPatternSource        = "dav-source-*"
	spillPatternPut           = "dav-put-*"
	baseChecksumMismatchMsg   = "Base checksum mismatch on"
	resultChecksumMismatchMsg = "Checksum mismatch for"
)

func parseOptionalMD5Header(val string) (string, error) {
	if val == "" {
		return "", nil
	}
	if _, err := svn.ParseChecksumHex(svn.ChecksumMD5, val); err != nil {
		return "", svn.ErrIncorrectParams
	}
	// Apache svn_checksum_parse_hex returns a NULL checksum for an all-zero digest,
	// treating it as a wildcard that always matches.
	if val == wildcardMD5Hex {
		return "", nil
	}
	return val, nil
}

// repos.c:2935-3025,3047-3086. Stage the fulltext before editing the
// transaction so a truncated request cannot install partial data.
func (q *request) put(p string, kind svn.NodeKind) error {
	if kind == svn.NodeDir {
		q.w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
	if q.tree == nil {
		return svn.ErrFSNotFound
	}
	diff := q.r.Header.Get(httpHeaderContentType) == davxml.Svndiff
	base, err := parseOptionalMD5Header(q.r.Header.Get(headerSVNBaseMD5))
	if err != nil {
		return err
	}
	resultMD5, err := parseOptionalMD5Header(q.r.Header.Get(headerSVNResultMD5))
	if err != nil {
		return err
	}
	var source io.ReadSeeker
	if diff {
		sourceBuf := spillbuf.Buffer{Pattern: spillPatternSource}
		defer func() { _ = sourceBuf.Close() }()
		var e error
		if source, e = q.readBase(&sourceBuf, p, kind, base); e != nil {
			return e
		}
	} else if base != "" {
		if e := q.verifyBaseMD5(p, kind, base); e != nil {
			return e
		}
	}
	out := spillbuf.Buffer{Pattern: spillPatternPut}
	defer func() { _ = out.Close() }()
	sum, err := stagePutPayload(q.ctx, q.r.Body, diff, source, &out)
	if err != nil {
		return err
	}
	if err = q.ctx.Err(); err != nil {
		return err
	}
	reader, err := out.Reader()
	if err != nil {
		return fmt.Errorf("open staged put buffer: %w", err)
	}
	if kind == svn.NodeNone {
		if err = q.tree.MakeFile(q.ctx, p); err != nil {
			return err
		}
	}
	if err = q.tree.ApplyText(q.ctx, p, reader); err != nil {
		return err
	}
	// Apache mod_dav_svn (libsvn_fs_fs/dag.c:1085-1110) checks
	// X-SVN-Result-Fulltext-MD5 when finalizing the edit, after the node and
	// its text have been written to the transaction. Preserving this order is
	// required for wire parity (e.g. a subsequent PUT with
	// X-SVN-Base-Fulltext-MD5 against the same txn observes the written bytes'
	// MD5 as "actual"); real SVN clients abort the transaction on error.
	if err = checkMD5(p, resultChecksumMismatchMsg, resultMD5, sum); err != nil {
		return err
	}
	q.w.Header().Set(headerSVNResultMD5, sum)
	if kind == svn.NodeNone {
		q.created()
	} else {
		q.w.WriteHeader(http.StatusNoContent)
	}
	return nil
}

// readBase stages the current text of p and checks it against the client's base checksum.
func (q *request) readBase(buf *spillbuf.Buffer, p string, kind svn.NodeKind, checksum string) (io.ReadSeeker, error) {
	if q.tree == nil {
		return nil, svn.ErrFSNotFound
	}
	var dst io.Writer = buf
	var h interface {
		io.Writer
		Sum([]byte) []byte
	}
	if checksum != "" {
		h = md5.New()
		dst = io.MultiWriter(buf, h)
	}
	if kind == svn.NodeFile {
		if e := q.tree.FileContents(q.ctx, p, dst); e != nil {
			return nil, e
		}
	}
	if h != nil {
		var mdSum [md5.Size]byte
		if e := checkMD5(p, baseChecksumMismatchMsg, checksum, hex.EncodeToString(h.Sum(mdSum[:0]))); e != nil {
			return nil, e
		}
	}
	source, e := buf.Reader()
	if e != nil {
		return nil, fmt.Errorf("open base buffer: %w", e)
	}
	return source, nil
}

// verifyBaseMD5 checks X-SVN-Base-Fulltext-MD5 on a fulltext PUT without
// staging the existing file into a spillbuf, using stored FSFS checksums in
// O(1) when available.
func (q *request) verifyBaseMD5(p string, kind svn.NodeKind, want string) error {
	if q.tree == nil {
		return svn.ErrFSNotFound
	}
	if kind != svn.NodeFile {
		return checkMD5(p, baseChecksumMismatchMsg, want, svn.EmptyMD5.Hex())
	}
	if summer, ok := q.tree.(interface {
		FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error)
	}); ok {
		sum, err := summer.FileChecksum(q.ctx, p, svn.ChecksumMD5)
		if err != nil {
			return err
		}
		if sum != nil {
			return checkMD5(p, baseChecksumMismatchMsg, want, sum.Hex())
		}
	}
	h := md5.New()
	if err := q.tree.FileContents(q.ctx, p, h); err != nil {
		return err
	}
	var mdSum [md5.Size]byte
	return checkMD5(p, baseChecksumMismatchMsg, want, hex.EncodeToString(h.Sum(mdSum[:0])))
}

type ctxReader struct {
	ctx context.Context //nolint:containedctx // short-lived adapter checking ctx.Err() per PUT body read
	r   io.Reader
}

func (cr ctxReader) Read(p []byte) (int, error) {
	if cr.ctx != nil {
		if err := cr.ctx.Err(); err != nil {
			return 0, err
		}
	}
	return cr.r.Read(p)
}

func stagePutPayload(ctx context.Context, body io.Reader, diff bool, source io.ReadSeeker, out io.Writer) (string, error) {
	if body == nil {
		body = http.NoBody
	}
	guarded := ctxReader{ctx: ctx, r: body}
	if diff {
		windows, err := delta.NewSvndiffReader(guarded)
		if err != nil {
			return "", err
		}
		digest, err := delta.Apply(source, out, windows, nil)
		if err != nil {
			return "", err
		}
		return digest.Hex(), nil
	}
	h := md5.New()
	chunk := acquireCopyBuf()
	defer releaseCopyBuf(chunk)
	for {
		n, readErr := guarded.Read(chunk[:])
		if n > 0 {
			if _, writeErr := out.Write(chunk[:n]); writeErr != nil {
				return "", fmt.Errorf("stage put body: %w", writeErr)
			}
			_, _ = h.Write(chunk[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			if _, isMaxBytes := errors.AsType[*http.MaxBytesError](readErr); isMaxBytes || errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				return "", readErr
			}
			return "", fmt.Errorf("stage put body: %w", readErr)
		}
	}
	var mdSum [md5.Size]byte
	return hex.EncodeToString(h.Sum(mdSum[:0])), nil
}

func checkMD5(p, which, want, got string) error {
	if want == "" || want == wildcardMD5Hex || strings.EqualFold(want, got) {
		return nil
	}
	if _, e := svn.ParseChecksumHex(svn.ChecksumMD5, want); e != nil {
		return svn.ErrIncorrectParams
	}
	return svn.NewError(svn.ErrChecksumMismatch, fmt.Sprintf("%s '%s':\n   expected:  %s\n     actual:  %s\n", which, p, want, got))
}
