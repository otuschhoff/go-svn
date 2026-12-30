package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestVerifyStreamingP2LAndAddressableIndexBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Multi-page P2L streaming verification (1 KiB P2L pages, 4-entry L2P pages).
	repoDir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	if err = os.WriteFile(filepath.Join(repoDir, "db", "fsfs.conf"), []byte("[io]\np2l-page-size = 1\nl2p-page-size = 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	tx, err := reopened.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		p := fmt.Sprintf("/item-%02d.txt", i)
		if err = tr.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = tr.ApplyText(ctx, p, bytes.NewReader(bytes.Repeat([]byte("abcd"), 300))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = reopened.Verify(ctx, 0, 1); err != nil {
		t.Fatalf("Verify(multi-page P2L+L2P) = %v", err)
	}

	// 2. parseP2LSection rejects short markers, truncated page bodies, and trailing bytes.
	if _, pErr := parseP2LSection(ctx, bytes.NewReader([]byte("P2L")), 3, 8, 0); !errors.Is(pErr, svn.ErrFSCorrupt) || !strings.Contains(pErr.Error(), "missing P2L index marker") {
		t.Fatalf("parseP2LSection(short marker) = %v, want ErrFSCorrupt('missing P2L index marker')", pErr)
	}

	var tmp [binary.MaxVarintLen64]byte
	buildP2L := func(pageSizeHeader uint64, extraPayload []byte) []byte {
		var b bytes.Buffer
		b.WriteString(p2lIndexMarker)
		b.Write(tmp[:binary.PutUvarint(tmp[:], 0)])              // firstRevision = 0
		b.Write(tmp[:binary.PutUvarint(tmp[:], 8)])              // declaredSize = 8
		b.Write(tmp[:binary.PutUvarint(tmp[:], 8)])              // pageSize = 8 (1 page)
		b.Write(tmp[:binary.PutUvarint(tmp[:], 1)])              // pageCount = 1
		b.Write(tmp[:binary.PutUvarint(tmp[:], pageSizeHeader)]) // encoded page size
		b.Write(extraPayload)
		return b.Bytes()
	}
	truncP2L := buildP2L(10, []byte{0, 8, 0, 0, 0})
	if _, pErr := parseP2LSection(ctx, bytes.NewReader(truncP2L), int64(len(truncP2L)), 8, 0); !errors.Is(pErr, svn.ErrFSCorrupt) || !strings.Contains(pErr.Error(), "truncated P2L page") {
		t.Fatalf("parseP2LSection(truncated page) = %v, want ErrFSCorrupt('truncated P2L page')", pErr)
	}
	extraP2L := buildP2L(5, []byte{0, 8, 0, 0, 0, 0xff})
	if _, pErr := parseP2LSection(ctx, bytes.NewReader(extraP2L), int64(len(extraP2L)), 8, 0); !errors.Is(pErr, svn.ErrFSCorrupt) || !strings.Contains(pErr.Error(), "P2L page size mismatch") {
		t.Fatalf("parseP2LSection(trailing byte) = %v, want ErrFSCorrupt('P2L page size mismatch')", pErr)
	}

	// 3. P2L header rejects pageSize > math.MaxInt (1<<63) on an otherwise
	// complete 1-page header (including its encoded page-size entry).
	var hugeP2L bytes.Buffer
	hugeP2L.Write(tmp[:binary.PutUvarint(tmp[:], 0)])     // firstRevision = 0
	hugeP2L.Write(tmp[:binary.PutUvarint(tmp[:], 8)])     // declaredSize = 8
	hugeP2L.Write(tmp[:binary.PutUvarint(tmp[:], 1<<63)]) // pageSize > math.MaxInt
	hugeP2L.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // pageCount = 1
	hugeP2L.WriteByte(0)                                  // page 0 encoded size = 0
	hugeReader := newSliceVarintReader(hugeP2L.Bytes())
	if _, _, hErr := hugeReader.readP2LHeader(ctx, 8, 0); !errors.Is(hErr, svn.ErrFSCorrupt) || !strings.Contains(hErr.Error(), "invalid P2L page size") {
		t.Fatalf("readP2LHeader(pageSize=1<<63) = %v, want ErrFSCorrupt('invalid P2L page size')", hErr)
	}

	// 4. L2P readHeader rejects pageSize > uint64(math.MaxInt)/l2pEntrySizeBytes
	// on an otherwise complete, valid 1-entry L2P section.
	var l2pSec bytes.Buffer
	l2pSec.WriteString(l2pIndexMarker)
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 0)])     // start rev = 0
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1<<62)]) // power-of-two > MaxInt/8
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // revisions = 1
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // pages = 1
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // rev 0 page count = 1
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // page 0 size in bytes = 1
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // page 0 entry count = 1
	l2pSec.WriteByte(0)                                  // page 0 payload: 1-byte signed varint delta 0
	l2pDigest := md5.Sum(l2pSec.Bytes())
	p2lDummy := []byte("P2L-INDEX\n")
	p2lDigest := md5.Sum(p2lDummy)

	var revBuf bytes.Buffer
	revBuf.WriteString("payload!")
	l2pOff := int64(revBuf.Len())
	revBuf.Write(l2pSec.Bytes())
	p2lOff := int64(revBuf.Len())
	revBuf.Write(p2lDummy)
	revBytes, err := appendLogicalFooter(&revBuf, l2pOff, l2pDigest, p2lOff, p2lDigest)
	if err != nil {
		t.Fatal(err)
	}

	if _, lErr := readHeader(ctx, bytes.NewReader(revBytes), int64(len(revBytes)), 0, 1); !errors.Is(lErr, svn.ErrFSCorrupt) || !strings.Contains(lErr.Error(), "invalid L2P page size") {
		t.Fatalf("readHeader(L2P pageSize=1<<62) = %v, want ErrFSCorrupt('invalid L2P page size')", lErr)
	}

	// checkMD5 stops reading subsequent 64 KiB chunks promptly when ctx is canceled.
	chunkCancelCtx, chunkCancel := context.WithCancel(ctx)
	defer chunkCancel()
	multiChunk := &cancelOnFirstChunkReader{total: fnvChecksumChunkSize * 3, cancel: chunkCancel}
	if mdErr := checkMD5(chunkCancelCtx, multiChunk, "00000000000000000000000000000000", "P2L"); !errors.Is(mdErr, context.Canceled) || multiChunk.reads != 1 {
		t.Fatalf("checkMD5(canceled after 1st chunk) = (%v, reads=%d), want (context.Canceled, 1)", mdErr, multiChunk.reads)
	}

	// 5. l2pHeader.readLocations rejects overflowing multi-page entry sums before allocation.
	maxEntries := int64(math.MaxInt) / l2pEntrySizeBytes
	overflowHdr := &l2pHeader{
		first: 0,
		revisions: [][]l2pPage{{
			{offset: 0, size: 1, entries: maxEntries},
			{offset: 1, size: 1, entries: 8},
		}},
	}
	if _, locErr := overflowHdr.readLocations(ctx, bytes.NewReader([]byte{0, 0})); !errors.Is(locErr, svn.ErrFSCorrupt) || !strings.Contains(locErr.Error(), "overflowing L2P entry count") {
		t.Fatalf("readLocations(overflowing totalEntries) = %v, want ErrFSCorrupt('overflowing L2P entry count')", locErr)
	}

	// 6. Non-EOF I/O errors during parseP2LSection (marker read and varint read)
	// propagate the underlying I/O error rather than masking it as ErrFSCorrupt.
	errDiskIO := errors.New("injected disk read failure")
	if _, ioErr := parseP2LSection(ctx, failingReader{err: errDiskIO}, 64, 8, 0); !errors.Is(ioErr, errDiskIO) || errors.Is(ioErr, svn.ErrFSCorrupt) {
		t.Fatalf("parseP2LSection(marker I/O error) = %v, want %v without ErrFSCorrupt", ioErr, errDiskIO)
	}
	prefixThenFail := &prefixThenErrReader{prefix: []byte(p2lIndexMarker), err: errDiskIO}
	if _, ioErr := parseP2LSection(ctx, prefixThenFail, 64, 8, 0); !errors.Is(ioErr, errDiskIO) || errors.Is(ioErr, svn.ErrFSCorrupt) {
		t.Fatalf("parseP2LSection(varint I/O error) = %v, want %v without ErrFSCorrupt", ioErr, errDiskIO)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

type cancelOnFirstChunkReader struct {
	total  int
	reads  int
	cancel context.CancelFunc
}

func (c *cancelOnFirstChunkReader) Read(dst []byte) (int, error) {
	if c.total <= 0 {
		return 0, io.EOF
	}
	c.reads++
	n := min(len(dst), c.total)
	clear(dst[:n])
	c.total -= n
	c.cancel()
	return n, nil
}

type prefixThenErrReader struct {
	prefix []byte
	err    error
}

func (p *prefixThenErrReader) Read(dst []byte) (int, error) {
	if len(p.prefix) == 0 {
		return 0, p.err
	}
	n := copy(dst, p.prefix)
	p.prefix = p.prefix[n:]
	return n, nil
}
