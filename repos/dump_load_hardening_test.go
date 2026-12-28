package repos

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	svnprops "github.com/otuschhoff/go-svn/props"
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

	// Format version 1 is accepted (matching Apache svnadmin load), including
	// legacy v1 node records that omit Prop-content-length / Text-content-length
	// (even when a property value itself contains literal "PROPS-END\n"), while
	// 0 and 4 are rejected.
	const v1PropVal = "line1\nPROPS-END\nline2"
	v1PropBlock := fmt.Sprintf("K 7\ncustomp\nV %d\n%s\nPROPS-END\n", len(v1PropVal), v1PropVal)
	const v1Body = "v1 legacy text\n"
	v1Stream := "SVN-fs-dump-format-version: 1\n\n" +
		"Revision-number: 0\nContent-length: 10\n\nPROPS-END\n\n" +
		"Revision-number: 1\nContent-length: 10\n\nPROPS-END\n\n" +
		"Node-path: v1dir\nNode-kind: dir\nNode-action: add\nContent-length: 10\n\nPROPS-END\n\n" +
		fmt.Sprintf("Node-path: v1dir/v1.txt\nNode-kind: file\nNode-action: add\nContent-length: %d\n\n%s%s\n\n", len(v1PropBlock)+len(v1Body), v1PropBlock, v1Body)
	if err = repo.Load(typedNilCtx, strings.NewReader(v1Stream), LoadOptions{}); err != nil {
		t.Fatalf("Load(legacy format v1 without Prop/Text-content-length) failed: %v", err)
	}
	r1Root, _, err := repo.Root(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var gotV1Text bytes.Buffer
	if err = r1Root.FileContents(ctx, "/v1dir/v1.txt", &gotV1Text); err != nil || gotV1Text.String() != v1Body {
		t.Fatalf("v1 loaded file text = (%q, %v), want %q", gotV1Text.String(), err, v1Body)
	}
	gotV1Props, err := r1Root.NodeProps(ctx, "/v1dir/v1.txt")
	if err != nil || string(gotV1Props["customp"]) != v1PropVal {
		t.Fatalf("v1 loaded file props = (%q, %v), want %q", gotV1Props["customp"], err, v1PropVal)
	}
	// MaxInt32 K/V length in a truncated v1 property block must fail cleanly without 32-bit overflow panic.
	if _, v1Err := v1PropBlockLen([]byte("K 2147483647\nx\n")); !errors.Is(v1Err, svn.ErrIncompleteData) {
		t.Fatalf("v1PropBlockLen(MaxInt32) = %v, want ErrIncompleteData", v1Err)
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

	// Call readDumpContent directly to exercise the large-read cancellation loop
	// and assert exact unwrapped context.Canceled identity (Tier 1).
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	bigPayload := bytes.Repeat([]byte("a"), initialDumpRecordAllocCap*2)
	if _, err = readDumpContent(canceled, bytes.NewReader(bigPayload), len(bigPayload)); err != context.Canceled { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 unwrapped pass-through
		t.Fatalf("readDumpContent(pre-canceled) = %v (%T), want exact context.Canceled", err, err)
	}

	// Cancellation arriving mid-stream between chunks also returns exact context.Canceled.
	midCtx, midCancel := context.WithCancel(ctx)
	defer midCancel()
	midReader := &cancelAfterFirstRead{data: bigPayload, cancel: midCancel}
	if _, err = readDumpContent(midCtx, midReader, len(bigPayload)); err != context.Canceled { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 unwrapped pass-through
		t.Fatalf("readDumpContent(mid-canceled) = %v (%T), want exact context.Canceled", err, err)
	}
}

func TestLoadCopySourceMD5AndAllZeroWildcardChecksums(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "checksum-repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// 1. All-zero Text-content-md5, Text-content-sha1, and Text-copy-source-md5 succeed
	// as Subversion wildcard checksums (matching Apache svnadmin load).
	const zeroMD5 = "00000000000000000000000000000000"
	const zeroSHA1 = "0000000000000000000000000000000000000000"
	const propsBlock = "PROPS-END\n"
	const body = "hello\n"
	wildcardDump := fmt.Sprintf(
		"SVN-fs-dump-format-version: 2\n\n"+
			"Revision-number: 1\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n"+
			"Node-path: src.txt\nNode-kind: file\nNode-action: add\n"+
			"Text-content-md5: %s\nText-content-sha1: %s\n"+
			"Prop-content-length: %d\nText-content-length: %d\nContent-length: %d\n\n%s%s\n\n"+
			"Revision-number: 2\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n"+
			"Node-path: copy-zero.txt\nNode-kind: file\nNode-action: add\n"+
			"Node-copyfrom-rev: 1\nNode-copyfrom-path: src.txt\n"+
			"Text-copy-source-md5: %s\n\n\n",
		zeroMD5, zeroSHA1,
		len(propsBlock), len(body), len(propsBlock)+len(body), propsBlock, body,
		zeroMD5,
	)
	if err = repo.Load(ctx, strings.NewReader(wildcardDump), LoadOptions{}); err != nil {
		t.Fatalf("Load(all-zero wildcard checksums) = %v, want nil", err)
	}

	// 2. Non-zero mismatched Text-copy-source-md5 fails with ErrChecksumMismatch (svnadmin E200014).
	const badCopyMD5Dump = "SVN-fs-dump-format-version: 2\n\n" +
		"Revision-number: 3\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n" +
		"Node-path: copy-bad.txt\nNode-kind: file\nNode-action: add\n" +
		"Node-copyfrom-rev: 1\nNode-copyfrom-path: src.txt\n" +
		"Text-copy-source-md5: 11111111111111111111111111111111\n\n\n"
	if err = repo.Load(ctx, strings.NewReader(badCopyMD5Dump), LoadOptions{}); !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("Load(mismatched Text-copy-source-md5) = %v, want ErrChecksumMismatch", err)
	}

	// 3. Malformed Text-copy-source-md5 hex fails with ErrBadChecksumParse (svnadmin E125012).
	const malformedCopyMD5Dump = "SVN-fs-dump-format-version: 2\n\n" +
		"Revision-number: 3\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n" +
		"Node-path: copy-malformed.txt\nNode-kind: file\nNode-action: add\n" +
		"Node-copyfrom-rev: 1\nNode-copyfrom-path: src.txt\n" +
		"Text-copy-source-md5: not-a-hex-md5\n\n\n"
	if err = repo.Load(ctx, strings.NewReader(malformedCopyMD5Dump), LoadOptions{}); !errors.Is(err, svn.ErrBadChecksumParse) {
		t.Fatalf("Load(malformed Text-copy-source-md5) = %v, want ErrBadChecksumParse", err)
	}

	// 4. Matching non-zero Text-copy-source-md5 and all-zero Text-delta-base-md5 succeed.
	var deltaDump bytes.Buffer
	if err = repo.Dump(ctx, &deltaDump, DumpOptions{StartRevision: 2, EndRevision: 2, Incremental: true, UseDeltas: true}); err != nil {
		t.Fatal(err)
	}
	root1, _, err := repo.Root(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	srcMD5, err := root1.FileChecksum(ctx, "/src.txt", svn.ChecksumMD5)
	if err != nil || srcMD5 == nil {
		t.Fatalf("FileChecksum(/src.txt) = (%v, %v)", srcMD5, err)
	}
	goodCopyDump := fmt.Sprintf(
		"SVN-fs-dump-format-version: 2\n\n"+
			"Revision-number: 3\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n"+
			"Node-path: copy-good.txt\nNode-kind: file\nNode-action: add\n"+
			"Node-copyfrom-rev: 1\nNode-copyfrom-path: src.txt\n"+
			"Text-copy-source-md5: %s\n\n\n",
		srcMD5.Hex(),
	)
	if err = repo.Load(ctx, strings.NewReader(goodCopyDump), LoadOptions{}); err != nil {
		t.Fatalf("Load(matching Text-copy-source-md5) = %v, want nil", err)
	}

	// Build a delta modification on copy-good.txt with all-zero Text-delta-base-md5.
	var diffBuf bytes.Buffer
	enc, err := delta.NewEncoder(&diffBuf, dumpDeltaSvndiffV1)
	if err != nil {
		t.Fatal(err)
	}
	const updatedBody = "hello world\n"
	if err = enc.Window(&delta.Window{
		TargetLength: len(updatedBody),
		Ops:          []delta.Op{{Kind: delta.OpNew, Length: len(updatedBody)}},
		NewData:      []byte(updatedBody),
	}); err != nil {
		t.Fatal(err)
	}
	if err = enc.Close(); err != nil {
		t.Fatal(err)
	}
	deltaZeroBaseDump := fmt.Sprintf(
		"SVN-fs-dump-format-version: 3\n\n"+
			"Revision-number: 4\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n"+
			"Node-path: copy-good.txt\nNode-kind: file\nNode-action: change\n"+
			"Text-delta: true\nText-delta-base-md5: %s\n"+
			"Text-content-length: %d\nContent-length: %d\n\n%s\n\n",
		zeroMD5, diffBuf.Len(), diffBuf.Len(), diffBuf.String(),
	)
	if err = repo.Load(ctx, strings.NewReader(deltaZeroBaseDump), LoadOptions{}); err != nil {
		t.Fatalf("Load(all-zero Text-delta-base-md5) = %v, want nil", err)
	}
	root4, _, err := repo.Root(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	gotData, err := ReadFile(ctx, root4, "/copy-good.txt")
	if err != nil || string(gotData) != updatedBody {
		t.Fatalf("ReadFile(/copy-good.txt@4) = (%q, %v), want %q", gotData, err, updatedBody)
	}

	// 5. Matching Text-copy-source-md5 with a mismatched Text-copy-source-sha1 is
	// accepted by Load (matching Apache svnadmin load / maybe_add_with_history).
	copyIgnoredSHA1Dump := fmt.Sprintf(
		"SVN-fs-dump-format-version: 2\n\n"+
			"Revision-number: 3\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n"+
			"Node-path: copy-sha1-ignored.txt\nNode-kind: file\nNode-action: add\n"+
			"Node-copyfrom-rev: 1\nNode-copyfrom-path: src.txt\n"+
			"Text-copy-source-md5: %s\n"+
			"Text-copy-source-sha1: 1111111111111111111111111111111111111111\n\n\n",
		srcMD5.Hex(),
	)
	if err = repo.Load(ctx, strings.NewReader(copyIgnoredSHA1Dump), LoadOptions{}); err != nil {
		t.Fatalf("Load(mismatched Text-copy-source-sha1 with valid md5) = %v, want nil", err)
	}

	// 6. Typed-nil *bufio.Reader returns ErrIncorrectParams cleanly, and > 16
	// properties round-trip through encodeDumpProperties / parseDumpProperties.
	var typedNilBufReader *bufio.Reader
	if err = repo.Load(ctx, typedNilBufReader, LoadOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Load(typed-nil *bufio.Reader) = %v, want ErrIncorrectParams", err)
	}
	manyProps := make(svn.Props, 20)
	for i := range 20 {
		manyProps[fmt.Sprintf("custom:key-%02d", i)] = []byte(fmt.Sprintf("val-%02d", i))
	}
	encodedMany := encodeDumpProperties(manyProps)
	decodedMany, err := parseDumpProperties(encodedMany, false, nil)
	if err != nil || len(decodedMany) != 20 || string(decodedMany["custom:key-19"]) != "val-19" {
		t.Fatalf("20-prop dump/load codec round-trip = (%v, %v)", len(decodedMany), err)
	}

	// 7. Cross-check against Apache svnadmin load when installed:
	//    all-zero wildcard checksums and mismatched Text-copy-source-sha1 succeed,
	//    mismatched Text-copy-source-md5 fails with E200014,
	//    and malformed Text-copy-source-md5 hex fails with E125012.
	svnadminBin, lookErr := exec.LookPath("svnadmin")
	if lookErr != nil {
		return
	}
	refDir := filepath.Join(t.TempDir(), "svnadmin-ref")
	if out, cErr := exec.CommandContext(ctx, svnadminBin, "create", refDir).CombinedOutput(); cErr != nil { //nolint:gosec // local svnadmin CLI conformity check in t.TempDir()
		t.Fatalf("svnadmin create: %v (%s)", cErr, out)
	}
	loadWild := exec.CommandContext(ctx, svnadminBin, "load", "-q", refDir) //nolint:gosec // local svnadmin CLI conformity check in t.TempDir()
	loadWild.Stdin = strings.NewReader(wildcardDump)
	if out, lErr := loadWild.CombinedOutput(); lErr != nil {
		t.Fatalf("svnadmin load(wildcardDump) failed: %v (%s)", lErr, out)
	}
	loadIgnoreSHA1 := exec.CommandContext(ctx, svnadminBin, "load", "-q", refDir) //nolint:gosec // local svnadmin CLI conformity check in t.TempDir()
	loadIgnoreSHA1.Stdin = strings.NewReader(copyIgnoredSHA1Dump)
	if out, lErr := loadIgnoreSHA1.CombinedOutput(); lErr != nil {
		t.Fatalf("svnadmin load(copyIgnoredSHA1Dump) failed: %v (%s)", lErr, out)
	}
	loadBad := exec.CommandContext(ctx, svnadminBin, "load", "-q", refDir) //nolint:gosec // local svnadmin CLI conformity check in t.TempDir()
	loadBad.Stdin = strings.NewReader(badCopyMD5Dump)
	if out, lErr := loadBad.CombinedOutput(); lErr == nil || !bytes.Contains(out, []byte("E200014")) {
		t.Fatalf("svnadmin load(badCopyMD5Dump) = (%v, %s), want E200014", lErr, out)
	}
	loadMalformed := exec.CommandContext(ctx, svnadminBin, "load", "-q", refDir) //nolint:gosec // local svnadmin CLI conformity check in t.TempDir()
	loadMalformed.Stdin = strings.NewReader(malformedCopyMD5Dump)
	if out, lErr := loadMalformed.CombinedOutput(); lErr == nil || !bytes.Contains(out, []byte("E125012")) {
		t.Fatalf("svnadmin load(malformedCopyMD5Dump) = (%v, %s), want E125012", lErr, out)
	}
}

func TestLoadNonEmptyRepoPreservesR0RevpropsAndDumpFlushesCallerBufio(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Source repository with custom r0 property and one revision.
	src, err := Create(ctx, filepath.Join(t.TempDir(), "src"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	if err = src.fs.ChangeRevisionProp(ctx, 0, svnprops.Date, []byte("2020-01-02T03:04:05.000000Z"), nil, true); err != nil {
		t.Fatal(err)
	}
	if err = src.fs.ChangeRevisionProp(ctx, 0, "custom:src-r0", []byte("from-src"), nil, true); err != nil {
		t.Fatal(err)
	}
	srcTxn, err := src.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	srcRoot, err := srcTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = srcRoot.MakeFile(ctx, "/hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err = srcRoot.ApplyText(ctx, "/hello.txt", strings.NewReader("hi\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = src.CommitTxn(ctx, srcTxn, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	// Dump via caller-supplied *bufio.Writer without manually calling Flush;
	// Dump must flush callerBuf before returning.
	var dumpRaw bytes.Buffer
	callerBuf := bufio.NewWriter(&dumpRaw)
	if err = src.Dump(ctx, callerBuf, DumpOptions{}); err != nil {
		t.Fatalf("Dump(caller *bufio.Writer) = %v", err)
	}
	if dumpRaw.Len() == 0 {
		t.Fatal("Dump did not flush caller *bufio.Writer")
	}

	// 1. Empty target repository (youngest == 0) DOES apply r0 revprops from the dump.
	emptyDst, err := Create(ctx, filepath.Join(t.TempDir(), "empty-dst"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = emptyDst.Close() })
	if err = emptyDst.Load(ctx, bytes.NewReader(dumpRaw.Bytes()), LoadOptions{}); err != nil {
		t.Fatalf("Load(into empty dst) = %v", err)
	}
	emptyR0, err := emptyDst.RevisionProps(ctx, 0)
	if err != nil || string(emptyR0["custom:src-r0"]) != "from-src" {
		t.Fatalf("empty dst r0 props = (%v, %v), want custom:src-r0=from-src", emptyR0, err)
	}

	// 2. Non-empty target repository (youngest > 0) MUST preserve its own r0 revprops
	// (matching Apache svnadmin load --parent-dir).
	nonEmptyDst, err := Create(ctx, filepath.Join(t.TempDir(), "nonempty-dst"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nonEmptyDst.Close() })
	if err = nonEmptyDst.fs.ChangeRevisionProp(ctx, 0, "svnsync:keep", []byte("must-survive"), nil, true); err != nil {
		t.Fatal(err)
	}
	dstTxn, err := nonEmptyDst.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dstRoot, err := dstTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = dstRoot.MakeDir(ctx, "/imported"); err != nil {
		t.Fatal(err)
	}
	if _, err = nonEmptyDst.CommitTxn(ctx, dstTxn, CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	origR0Props, err := nonEmptyDst.RevisionProps(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = nonEmptyDst.Load(ctx, bufio.NewReader(bytes.NewReader(dumpRaw.Bytes())), LoadOptions{ParentDir: "/imported"}); err != nil {
		t.Fatalf("Load(into non-empty dst) = %v", err)
	}
	afterR0Props, err := nonEmptyDst.RevisionProps(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterR0Props["svnsync:keep"]) != "must-survive" || string(afterR0Props[svnprops.Date]) != string(origR0Props[svnprops.Date]) {
		t.Fatalf("non-empty Load clobbered existing r0 revprops: got %v, want %v", afterR0Props, origR0Props)
	}
	if _, leaked := afterR0Props["custom:src-r0"]; leaked {
		t.Fatalf("non-empty Load applied source r0 revprop onto non-empty repo: %v", afterR0Props)
	}

	// 3. Cross-check against Apache svnadmin load --parent-dir when installed.
	svnadminBin, lookErr := exec.LookPath("svnadmin")
	if lookErr != nil {
		return
	}
	refDir := filepath.Join(t.TempDir(), "svnadmin-nonempty")
	refRepo, err := Create(ctx, refDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	if err = refRepo.fs.ChangeRevisionProp(ctx, 0, "svnsync:keep", []byte("must-survive"), nil, true); err != nil {
		t.Fatal(err)
	}
	refTxn, err := refRepo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	refRoot, err := refTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = refRoot.MakeDir(ctx, "/imported"); err != nil {
		t.Fatal(err)
	}
	if _, err = refRepo.CommitTxn(ctx, refTxn, CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = refRepo.Close()

	cmd := exec.CommandContext(ctx, svnadminBin, "load", "-q", "--parent-dir", "/imported", refDir) //nolint:gosec // local svnadmin CLI conformity check in t.TempDir()
	cmd.Stdin = bytes.NewReader(dumpRaw.Bytes())
	if out, lErr := cmd.CombinedOutput(); lErr != nil {
		t.Fatalf("svnadmin load --parent-dir failed: %v (%s)", lErr, out)
	}
	reopened, err := Open(ctx, refDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	refR0, err := reopened.RevisionProps(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if string(refR0["svnsync:keep"]) != "must-survive" {
		t.Fatalf("Apache svnadmin did not preserve r0 svnsync:keep: %v", refR0)
	}
	if _, leaked := refR0["custom:src-r0"]; leaked {
		t.Fatalf("Apache svnadmin unexpectedly applied source r0 prop: %v", refR0)
	}
}

type cancelAfterFirstRead struct {
	data   []byte
	offset int
	cancel context.CancelFunc
}

func (r *cancelAfterFirstRead) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	return n, nil
}
