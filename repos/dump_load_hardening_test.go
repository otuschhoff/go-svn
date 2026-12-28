package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

type typedNilDumpCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilDumpCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilDumpCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilDumpCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilDumpCtx) Value(key any) any           { return c.parent.Value(key) }

type unbufferedSliceWriter struct {
	buf []byte
}

func (w *unbufferedSliceWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	return len(p), nil
}

type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestDumpLoadFormatV1ConcatenatedStreamsMissingHeaderAndTypedNil(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var typedNilCtx *typedNilDumpCtx
	var typedNilReader *bytes.Reader
	var typedNilWriter *bytes.Buffer

	repo, err := Create(ctx, filepath.Join(t.TempDir(), "src"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// Typed-nil reader/writer are rejected cleanly without panicking.
	if err = repo.Load(typedNilCtx, typedNilReader, LoadOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Load(typedNilReader) = %v, want ErrIncorrectParams", err)
	}
	if err = repo.Dump(typedNilCtx, typedNilWriter, DumpOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Dump(typedNilWriter) = %v, want ErrIncorrectParams", err)
	}

	// Caller io.Writer errors pass through Dump directly (Tier 1).
	sentinelErr := errors.New("custom writer failure")
	if err = repo.Dump(ctx, failingWriter{err: sentinelErr}, DumpOptions{}); !errors.Is(err, sentinelErr) {
		t.Fatalf("Dump(failingWriter) = %v, want sentinelErr", err)
	}

	// Missing SVN-fs-dump-format-version before UUID or Revision-number is rejected (matches svnadmin E140001).
	for _, missingVer := range []string{
		"UUID: 00000000-0000-0000-0000-000000000000\n\n",
		"Revision-number: 0\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n",
	} {
		if err = repo.Load(ctx, strings.NewReader(missingVer), LoadOptions{UUID: UUIDForce}); !errors.Is(err, svn.ErrMalformedFile) {
			t.Fatalf("Load(missing format version %q) = %v, want ErrMalformedFile", missingVer, err)
		}
	}

	// Format version 1 is accepted (matching Apache svnadmin load), while 0 and 4 are rejected.
	const v1Stream = "SVN-fs-dump-format-version: 1\n\n" +
		"Revision-number: 0\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n" +
		"Revision-number: 1\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n" +
		"Node-path: v1.txt\nNode-kind: file\nNode-action: add\nProp-content-length: 10\nText-content-length: 3\nContent-length: 13\n\nPROPS-END\nv1\n\n\n"
	if err = repo.Load(typedNilCtx, strings.NewReader(v1Stream), LoadOptions{}); err != nil {
		t.Fatalf("Load(format v1) failed: %v", err)
	}
	for _, badVer := range []string{"0", "4"} {
		badStream := "SVN-fs-dump-format-version: " + badVer + "\n\n"
		if err = repo.Load(ctx, strings.NewReader(badStream), LoadOptions{}); !errors.Is(err, svn.ErrMalformedFile) {
			t.Fatalf("Load(format v%s) = %v, want ErrMalformedFile", badVer, err)
		}
	}

	// Dump through an unbuffered io.Writer uses the pooled 32 KiB bufio.Writer and flushes cleanly.
	var unbuf unbufferedSliceWriter
	if err = repo.Dump(typedNilCtx, &unbuf, DumpOptions{}); err != nil {
		t.Fatalf("Dump(unbuffered writer) = %v", err)
	}

	// Concatenated dump streams (part1 r0:1 + incremental part2 r2 with a different UUID)
	// flush r1 and refresh youngest before evaluating part2's UUID under UUIDDefault.
	txn, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/r2.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/r2.txt", strings.NewReader("two\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	var part1, part2 bytes.Buffer
	if err = repo.Dump(ctx, &part1, DumpOptions{StartRevision: 0, EndRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if err = repo.Dump(ctx, &part2, DumpOptions{StartRevision: 2, EndRevision: 2, Incremental: true, UseDeltas: true}); err != nil {
		t.Fatal(err)
	}
	origUUID, err := repo.UUID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	part2DiffUUID := strings.Replace(part2.String(), origUUID, "11111111-2222-3333-4444-555555555555", 1)

	dst, err := Create(ctx, filepath.Join(t.TempDir(), "dst"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })
	if err = dst.Load(ctx, io.MultiReader(&part1, strings.NewReader(part2DiffUUID)), LoadOptions{UUID: UUIDDefault}); err != nil {
		t.Fatalf("Load(concatenated streams) = %v", err)
	}
	youngest, err := dst.Youngest(ctx)
	if err != nil || youngest != 2 {
		t.Fatalf("concatenated Load youngest = (%d, %v), want 2", youngest, err)
	}
	gotUUID, err := dst.UUID(ctx)
	if err != nil || gotUUID != origUUID {
		t.Fatalf("concatenated Load UUID = (%q, %v), want first stream UUID %q", gotUUID, err, origUUID)
	}

	// Canceled context during large readDumpContent returns context.Canceled directly (Tier 1).
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	bigHeader := fmt.Sprintf("SVN-fs-dump-format-version: 2\n\nNode-path: x\nContent-length: %d\n\n", initialDumpRecordAllocCap*2)
	if err = dst.Load(canceled, strings.NewReader(bigHeader), LoadOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Load(canceled) = %v, want context.Canceled", err)
	}
}
