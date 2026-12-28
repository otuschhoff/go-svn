package svnproto

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

type trackingSVNProtoDelta struct {
	closed bool
}

func (d *trackingSVNProtoDelta) NextWindow() (*delta.Window, error) {
	return nil, context.Canceled
}

func (d *trackingSVNProtoDelta) Close() error {
	d.closed = true
	return nil
}

func TestCommitEditorRejectsInvalidMergeinfoWithExactSVNServeError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	err := validateCommitNodeProp(ctx, "/trunk/a.txt", props.Mergeinfo, []byte("badinfo"))
	if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrMergeinfoParseError {
		t.Fatalf("validateCommitNodeProp(bad syntax) = %v, want ErrMergeinfoParseError (200020)", err)
	}
	if !strings.Contains(err.Error(), "Commit rejected because mergeinfo on '/trunk/a.txt' is syntactically invalid") {
		t.Fatalf("unexpected error message: %v", err)
	}

	nulErr := validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, []byte("/a:1\x00junk"))
	if code, ok := svn.ErrorCode(nulErr); !ok || code != svn.ErrMergeinfoParseError {
		t.Fatalf("validateCommitNodeProp(NUL) = %v, want ErrMergeinfoParseError (200020)", nulErr)
	}
	if !strings.Contains(nulErr.Error(), "Commit rejected because mergeinfo on '/trunk' contains unexpected string terminator") {
		t.Fatalf("unexpected NUL error message: %v", nulErr)
	}

	// Valid mergeinfo (including relative/canonicalizable paths, repeated paths
	// with differing inheritance across lines, trailing comma directly before LF,
	// MaxInt32, and 10-digit leading-zero revisions per Apache svn_mergeinfo_parse)
	// and nil deletion values pass cleanly.
	for _, valid := range []string{
		"",
		"/branches/b1:2-4\n",
		"trunk:1\n",
		"/trunk/:1\n",
		"//trunk: \v1,2\n",
		"/trunk:1,\n",
		"/trunk:1,\n/b:2",
		"trunk:1-5\n/trunk:3-4*",
		"/trunk:2147483647",
		"/trunk:0000000001",
	} {
		if err = validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, []byte(valid)); err != nil {
			t.Fatalf("validateCommitNodeProp(valid %q) = %v", valid, err)
		}
	}
	if err = validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, nil); err != nil {
		t.Fatalf("validateCommitNodeProp(delete nil) = %v", err)
	}

	// Same-line inheritance conflicts, trailing comma at EOF or before CR, empty
	// comma-only ranges, blank lines, CRLF in rangelists, spaces around commas,
	// revisions > MaxInt32, and >10-digit revision tokens fail with ErrMergeinfoParseError.
	for _, invalid := range []string{
		"/trunk:1-5,3-4*",
		"/trunk:1,",
		"/trunk:1\r\n",
		"/trunk:1,\r\n",
		"badinfo\r\n",
		"bad\xff",
		"/trunk:,\n",
		"/trunk:1,,\n",
		"\n",
		"\r\n",
		"/trunk:1\n\n/b:2",
		"/trunk:1 ,2",
		"/trunk:2147483648",
		"/trunk:00000000001",
	} {
		err = validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, []byte(invalid))
		if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrMergeinfoParseError {
			t.Fatalf("validateCommitNodeProp(invalid %q) = %v (code=%v ok=%v), want ErrMergeinfoParseError (200020)", invalid, err, code, ok)
		}
	}

	// Multi-failure precedence matching Apache libsvn_repos/fs-wrap.c:
	// - NUL + CRLF or NUL + invalid UTF-8 surfaces E200020 ("unexpected string terminator").
	for _, nulCombo := range [][]byte{[]byte("/trunk:1\x00\r\n"), []byte("/trunk:\xff\x00")} {
		err = validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, nulCombo)
		if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrMergeinfoParseError || !strings.Contains(err.Error(), "unexpected string terminator") {
			t.Fatalf("validateCommitNodeProp(NUL combo %q) = %v, want E200020 unexpected string terminator", nulCombo, err)
		}
	}
	// - Syntactically valid rangelist with invalid UTF-8 or CR in the path falls through
	//   to repos.ValidateWriteProp -> E125005 / E125017.
	err = validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, []byte("/\xff:1"))
	if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrBadPropertyValue {
		t.Fatalf("validateCommitNodeProp(bad UTF-8 path) = %v (code=%v ok=%v), want ErrBadPropertyValue (125005)", err, code, ok)
	}
	err = validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, []byte("/a\rb:1"))
	if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrBadPropertyValue || !errors.Is(err, svn.ErrBadPropertyValueEol) {
		t.Fatalf("validateCommitNodeProp(CR in path) = %v (code=%v ok=%v), want ErrBadPropertyValue/ErrBadPropertyValueEol", err, code, ok)
	}
	err = validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, []byte("/trunk:\r1"))
	if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrBadPropertyValue || !errors.Is(err, svn.ErrBadPropertyValueEol) {
		t.Fatalf("validateCommitNodeProp(leading CR before rev) = %v (code=%v ok=%v), want ErrBadPropertyValue/ErrBadPropertyValueEol", err, code, ok)
	}

	// Pre-canceled context returns unwrapped context.Canceled directly (Tier 1).
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = validateCommitNodeProp(canceled, "/trunk", props.Mergeinfo, []byte("/a:1\n/a:3\n")); err != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("validateCommitNodeProp(canceled) = %v, want context.Canceled", err)
	}

	// Large repeated-path input scales in O(N log N) without quadratic merge churn.
	var manyLines strings.Builder
	for i := range 20000 {
		manyLines.WriteString("/a:")
		manyLines.WriteString(strconv.Itoa(i*2 + 1))
		manyLines.WriteByte('\n')
	}
	if err = validateCommitNodeProp(ctx, "/trunk", props.Mergeinfo, []byte(manyLines.String())); err != nil {
		t.Fatalf("validateCommitNodeProp(20k repeated-path lines) = %v", err)
	}

	// Repeated "1,1,1,..." coalesces inline in O(1) memory, unsorted duplicates
	// compact in-place within the budget, and >maxRanges distinct disjoint ranges
	// fail cleanly with ErrMergeinfoParseError instead of allocating unboundedly.
	repeatedOne := strings.Repeat("1,", 100000) + "1"
	gotOne, err := appendCommitRangelist(ctx, nil, repeatedOne, 4)
	if err != nil || len(gotOne) != 1 || gotOne[0] != (commitMergeRange{start: 0, end: 1, inheritable: true}) {
		t.Fatalf("appendCommitRangelist(100k repeated '1') = (%+v, %v), want single coalesced range", gotOne, err)
	}
	unsortedDup := strings.Repeat("3,1,", 64) + "3,1"
	gotUnsorted, err := appendCommitRangelist(ctx, nil, unsortedDup, 4)
	if err != nil || len(gotUnsorted) != 2 {
		t.Fatalf("appendCommitRangelist(unsorted duplicates) = (%+v, %v), want 2 ranges", gotUnsorted, err)
	}
	// Near-budget alternating duplicates (maxRanges-1 disjoint odd revisions followed
	// by tens of thousands of "1,3,1,3,...") amortize compaction in O(N log M).
	const nearBudget = 2048
	var altDup strings.Builder
	for i := range nearBudget - 1 {
		if i > 0 {
			altDup.WriteByte(',')
		}
		altDup.WriteString(strconv.Itoa(i*2 + 1))
	}
	for range 25000 {
		altDup.WriteString(",1,3")
	}
	gotAlt, err := appendCommitRangelist(ctx, nil, altDup.String(), nearBudget)
	if err != nil || len(gotAlt) != nearBudget-1 {
		t.Fatalf("appendCommitRangelist(near-budget alternating duplicates) = (len=%d, %v), want (%d, nil)", len(gotAlt), err, nearBudget-1)
	}
	if _, err = appendCommitRangelist(ctx, nil, "1,3,5,7,9", 4); !errors.Is(err, svn.ErrMergeinfoParseError) {
		t.Fatalf("appendCommitRangelist(exceeds maxRanges) = %v, want ErrMergeinfoParseError", err)
	}

	// Verify full end-to-end ra_svn wire parity on a subpath session (svn://h/repo/trunk).
	s := newServer(t)
	mkTrunk := hello + "( EXTERNAL ( ) ) " +
		"( commit ( 8:mk trunk ) ) ( open-root ( ( 0 ) 1:r ) ) ( add-dir ( 5:trunk 1:r 1:d ( ) ) ) ( close-dir ( 1:d ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out1 bytes.Buffer
	c1 := connection{reader: rasvn.NewReader(strings.NewReader(mkTrunk)), writer: rasvn.NewWriter(&out1), tunnelUser: "alice"}
	if err = c1.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = c1.commands(ctx); err != nil {
		testutil.Close(t, c1.session)
		t.Fatal(err)
	}
	testutil.Close(t, c1.session)

	subpathHello := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:test ) ) ( open-root ( ( 1 ) 1:r ) ) ( add-file ( 5:a.txt 1:r 1:f ( ) ) ) " +
		"( change-file-prop ( 1:f 13:svn:mergeinfo ( 7:badinfo ) ) ) ( close-file ( 1:f ( ) ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out2 bytes.Buffer
	c2 := connection{reader: rasvn.NewReader(strings.NewReader(subpathHello)), writer: rasvn.NewWriter(&out2), tunnelUser: "alice"}
	if err = c2.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c2.session)
	out2.Reset()
	_ = c2.commands(ctx)
	_ = c2.writer.Flush()
	if !strings.Contains(out2.String(), "200020") || !strings.Contains(out2.String(), "Commit rejected because mergeinfo on '/trunk/a.txt' is syntactically invalid") {
		t.Fatalf("unexpected subpath mergeinfo wire output: %s", out2.String())
	}

	// Verify nested edit-root-relative paths (add-dir "a" -> add-dir "a/b" -> add-file "a/b/c.txt")
	// do not duplicate parent segments in diagnostics (must report '/trunk/a/b/c.txt', not '/trunk/a/a/b/...').
	nestedAddWire := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:test ) ) ( open-root ( ( 1 ) 1:r ) ) " +
		"( add-dir ( 1:a 1:r 2:d1 ( ) ) ) " +
		"( add-dir ( 3:a/b 2:d1 2:d2 ( ) ) ) " +
		"( add-file ( 9:a/b/c.txt 2:d2 2:f1 ( ) ) ) " +
		"( change-file-prop ( 2:f1 13:svn:mergeinfo ( 7:badinfo ) ) ) " +
		"( close-file ( 2:f1 ( ) ) ) ( close-dir ( 2:d2 ) ) ( close-dir ( 2:d1 ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out3 bytes.Buffer
	c3 := connection{reader: rasvn.NewReader(strings.NewReader(nestedAddWire)), writer: rasvn.NewWriter(&out3), tunnelUser: "alice"}
	if err = c3.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c3.session)
	out3.Reset()
	_ = c3.commands(ctx)
	_ = c3.writer.Flush()
	if !strings.Contains(out3.String(), "Commit rejected because mergeinfo on '/trunk/a/b/c.txt' is syntactically invalid") {
		t.Fatalf("nested add-dir/add-file duplicated path segment: %s", out3.String())
	}

	// Commit /trunk/a/b/c.txt cleanly, then verify open-dir "a" -> open-dir "a/b" -> open-file "a/b/c.txt"
	// also resolves edit-root-relative paths accurately for both directory and file batons.
	seedNested := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:seed ) ) ( open-root ( ( 1 ) 1:r ) ) " +
		"( add-dir ( 1:a 1:r 2:d1 ( ) ) ) " +
		"( add-dir ( 3:a/b 2:d1 2:d2 ( ) ) ) " +
		"( add-file ( 9:a/b/c.txt 2:d2 2:f1 ( ) ) ) " +
		"( close-file ( 2:f1 ( ) ) ) ( close-dir ( 2:d2 ) ) ( close-dir ( 2:d1 ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var outSeed bytes.Buffer
	cSeed := connection{reader: rasvn.NewReader(strings.NewReader(seedNested)), writer: rasvn.NewWriter(&outSeed), tunnelUser: "alice"}
	if err = cSeed.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = cSeed.commands(ctx); err != nil {
		testutil.Close(t, cSeed.session)
		t.Fatal(err)
	}
	testutil.Close(t, cSeed.session)

	nestedOpenDirWire := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:test ) ) ( open-root ( ( 2 ) 1:r ) ) " +
		"( open-dir ( 1:a 1:r 2:d1 ( 2 ) ) ) " +
		"( open-dir ( 3:a/b 2:d1 2:d2 ( 2 ) ) ) " +
		"( change-dir-prop ( 2:d2 13:svn:mergeinfo ( 7:badinfo ) ) ) " +
		"( close-dir ( 2:d2 ) ) ( close-dir ( 2:d1 ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out4 bytes.Buffer
	c4 := connection{reader: rasvn.NewReader(strings.NewReader(nestedOpenDirWire)), writer: rasvn.NewWriter(&out4), tunnelUser: "alice"}
	if err = c4.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c4.session)
	out4.Reset()
	_ = c4.commands(ctx)
	_ = c4.writer.Flush()
	if !strings.Contains(out4.String(), "Commit rejected because mergeinfo on '/trunk/a/b' is syntactically invalid") {
		t.Fatalf("nested open-dir duplicated path segment: %s", out4.String())
	}

	nestedOpenFileWire := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:test ) ) ( open-root ( ( 2 ) 1:r ) ) " +
		"( open-dir ( 1:a 1:r 2:d1 ( 2 ) ) ) " +
		"( open-dir ( 3:a/b 2:d1 2:d2 ( 2 ) ) ) " +
		"( open-file ( 9:a/b/c.txt 2:d2 2:f1 ( 2 ) ) ) " +
		"( change-file-prop ( 2:f1 13:svn:mergeinfo ( 7:badinfo ) ) ) " +
		"( close-file ( 2:f1 ( ) ) ) ( close-dir ( 2:d2 ) ) ( close-dir ( 2:d1 ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out5 bytes.Buffer
	c5 := connection{reader: rasvn.NewReader(strings.NewReader(nestedOpenFileWire)), writer: rasvn.NewWriter(&out5), tunnelUser: "alice"}
	if err = c5.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c5.session)
	out5.Reset()
	_ = c5.commands(ctx)
	_ = c5.writer.Flush()
	if !strings.Contains(out5.String(), "Commit rejected because mergeinfo on '/trunk/a/b/c.txt' is syntactically invalid") {
		t.Fatalf("nested open-file duplicated path segment: %s", out5.String())
	}

	// Relative merge-source path (trunk:1) succeeds over ra_svn and preserves original bytes.
	relWire := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 3:rel ) ) ( open-root ( ( 2 ) 1:r ) ) " +
		"( change-dir-prop ( 1:r 13:svn:mergeinfo ( 7:trunk:1 ) ) ) " +
		"( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var outRel bytes.Buffer
	cRel := connection{reader: rasvn.NewReader(strings.NewReader(relWire)), writer: rasvn.NewWriter(&outRel), tunnelUser: "alice"}
	if err = cRel.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, cRel.session)
	outRel.Reset()
	if err = cRel.commands(ctx); err != nil {
		t.Fatalf("relative mergeinfo commit failed: %v (wire=%s)", err, outRel.String())
	}
	_, _, props3, err := cRel.session.GetDir(ctx, "", 3, 0)
	if err != nil || string(props3[props.Mergeinfo]) != "trunk:1" {
		t.Fatalf("stored relative mergeinfo = (%q, %v), want %q", props3[props.Mergeinfo], err, "trunk:1")
	}
}

func TestSVNServeMergeinfoParityOracle(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip("svnadmin not installed")
	}
	if _, err := exec.LookPath("svnserve"); err != nil {
		t.Skip("svnserve not installed")
	}
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if out, createErr := exec.CommandContext(ctx, "svnadmin", "create", repoDir).CombinedOutput(); createErr != nil { //nolint:gosec // test-only invocation of local Apache svnadmin binary
		t.Fatalf("svnadmin create: %v: %s", createErr, out)
	}
	wire := "( 2 ( edit-pipeline svndiff1 absent-entries depth mergeinfo log-revprops ) 15:svn://localhost 10:SVN/1.15.0 ( ) ) " +
		"( ANONYMOUS ( 0: ) ) " +
		"( commit ( 4:test ( ) false ( ( 7:svn:log 4:test ) ) ) ) " +
		"( open-root ( ( 0 ) 2:d0 ) ) " +
		"( change-dir-prop ( 2:d0 13:svn:mergeinfo ( 7:badinfo ) ) ) " +
		"( close-dir ( 2:d0 ) ) ( close-edit ( ) ) "
	// Default svnserve anon-access is read; pass a custom config enabling write.
	confPath := filepath.Join(t.TempDir(), "svnserve.conf")
	if writeErr := os.WriteFile(confPath, []byte("[general]\nanon-access = write\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	cmd := exec.CommandContext(ctx, "svnserve", "-i", "-r", repoDir, "--config-file", confPath) //nolint:gosec // test-only invocation of local Apache svnserve binary
	cmd.Stdin = strings.NewReader(wire)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("svnserve -i: %v: %s", err, out)
	}
	if !bytes.Contains(out, []byte("200020")) || !bytes.Contains(out, []byte("Commit rejected because mergeinfo on '/' is syntactically invalid")) {
		t.Fatalf("unexpected svnserve output: %s", out)
	}

	// Cross-check Apache svnserve parity for accepted, rejected, and multi-failure
	// precedence edge cases (exact wire error code + diagnostic substring).
	for _, tc := range []struct {
		name      string
		value     string
		wantCode  svn.Code // 0 means commit must succeed
		wantMatch string
	}{
		{"relative_path", "trunk:1", 0, ""},
		{"trailing_comma_before_lf", "/trunk:1,\n", 0, ""},
		{"repeated_path_diff_inh", "trunk:1-5\n/trunk:3-4*", 0, ""},
		{"trailing_comma_at_eof", "/trunk:1,", svn.ErrMergeinfoParseError, "syntactically invalid"},
		{"rev_over_max_int32", "/trunk:2147483648", svn.ErrMergeinfoParseError, "syntactically invalid"},
		{"rev_over_10_digits", "/trunk:00000000001", svn.ErrMergeinfoParseError, "syntactically invalid"},
		{"crlf_in_rangelist", "/trunk:1\r\n", svn.ErrMergeinfoParseError, "syntactically invalid"},
		{"bad_syntax_and_crlf", "badinfo\r\n", svn.ErrMergeinfoParseError, "syntactically invalid"},
		{"bad_syntax_and_utf8", "bad\xff", svn.ErrMergeinfoParseError, "syntactically invalid"},
		{"nul_and_crlf", "/trunk:1\x00\r\n", svn.ErrMergeinfoParseError, "unexpected string terminator"},
		{"nul_and_bad_utf8", "/trunk:\xff\x00", svn.ErrMergeinfoParseError, "unexpected string terminator"},
		{"bad_utf8_path_valid_rev", "/\xff:1", svn.ErrBadPropertyValue, "UTF-8"},
		{"cr_in_path_valid_rev", "/a\rb:1", svn.ErrBadPropertyValueEol, "non-LF"},
		{"leading_cr_before_rev", "/trunk:\r1", svn.ErrBadPropertyValueEol, "non-LF"},
	} {
		caseRepo := filepath.Join(t.TempDir(), tc.name)
		if createOut, createErr := exec.CommandContext(ctx, "svnadmin", "create", caseRepo).CombinedOutput(); createErr != nil { //nolint:gosec // test-only invocation of local Apache svnadmin binary
			t.Fatalf("svnadmin create (%s): %v: %s", tc.name, createErr, createOut)
		}
		caseWire := "( 2 ( edit-pipeline svndiff1 absent-entries depth mergeinfo log-revprops ) 15:svn://localhost 10:SVN/1.15.0 ( ) ) " +
			"( ANONYMOUS ( 0: ) ) " +
			"( commit ( 4:test ( ) false ( ( 7:svn:log 4:test ) ) ) ) " +
			"( open-root ( ( 0 ) 2:d0 ) ) " +
			"( change-dir-prop ( 2:d0 13:svn:mergeinfo ( " + strconv.Itoa(len(tc.value)) + ":" + tc.value + " ) ) ) " +
			"( close-dir ( 2:d0 ) ) ( close-edit ( ) ) "
		caseCmd := exec.CommandContext(ctx, "svnserve", "-i", "-r", caseRepo, "--config-file", confPath) //nolint:gosec // test-only invocation of local Apache svnserve binary
		caseCmd.Stdin = strings.NewReader(caseWire)
		caseOut, caseErr := caseCmd.CombinedOutput()
		if caseErr != nil {
			t.Fatalf("svnserve -i (%s): %v: %s", tc.name, caseErr, caseOut)
		}
		if tc.wantCode == 0 {
			if bytes.Contains(caseOut, []byte("failure (")) {
				t.Fatalf("Apache svnserve (%s, %q) unexpectedly failed: %s", tc.name, tc.value, caseOut)
			}
		} else {
			codeStr := strconv.Itoa(int(tc.wantCode))
			if !bytes.Contains(caseOut, []byte(codeStr)) || !bytes.Contains(caseOut, []byte(tc.wantMatch)) {
				t.Fatalf("Apache svnserve (%s, %q): want code %s + %q, got: %s", tc.name, tc.value, codeStr, tc.wantMatch, caseOut)
			}
		}

		// Mirror the exact same input against our own validateCommitNodeProp.
		localErr := validateCommitNodeProp(ctx, "/", props.Mergeinfo, []byte(tc.value))
		if tc.wantCode == 0 {
			if localErr != nil {
				t.Fatalf("validateCommitNodeProp(%s, %q) = %v, want nil (Apache accepted)", tc.name, tc.value, localErr)
			}
			continue
		}
		if !errors.Is(localErr, tc.wantCode) {
			t.Fatalf("validateCommitNodeProp(%s, %q) = %v, want error containing %d", tc.name, tc.value, localErr, tc.wantCode)
		}
	}
}

func TestFileRevClosesDeltaStreamAndSendListEntryWireParity(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stream := &trackingSVNProtoDelta{}
	conn := &connection{writer: rasvn.NewWriter(&bytes.Buffer{})}
	if err := conn.fileRev(ctx, ra.FileRevision{Path: "/a.txt", Revision: 1, Delta: stream}); !errors.Is(err, context.Canceled) {
		t.Fatalf("fileRev(canceled) = %v, want context.Canceled", err)
	}
	if !stream.closed {
		t.Fatal("fileRev did not close rev.Delta on canceled context")
	}

	ts := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	entry := &svn.Dirent{
		Kind:       svn.NodeFile,
		Size:       42,
		HasProps:   true,
		CreatedRev: 7,
		Time:       ts,
		LastAuthor: "alice",
	}
	cases := []struct {
		fields svn.DirentFields
		want   string
	}{
		{
			fields: svn.DirentKind,
			want:   "( 9:dir/a.txt file ) ",
		},
		{
			fields: svn.DirentAll,
			want:   "( 9:dir/a.txt file ( 42 ) ( true ) ( 7 ) ( 27:2026-04-15T12:00:00.000000Z ) ( 5:alice ) ) ",
		},
		{
			fields: svn.DirentSize | svn.DirentTime,
			want:   "( 9:dir/a.txt unknown ( 42 ) ( ) ( ) ( 27:2026-04-15T12:00:00.000000Z ) ( ) ) ",
		},
	}
	for _, tc := range cases {
		var gotBuf bytes.Buffer
		c := &connection{writer: rasvn.NewWriter(&gotBuf)}
		if err := c.sendListEntry("dir/a.txt", entry, tc.fields); err != nil {
			t.Fatal(err)
		}
		if err := c.writer.Flush(); err != nil {
			t.Fatal(err)
		}
		if gotBuf.String() != tc.want {
			t.Fatalf("sendListEntry(fields=%v) = %q, want %q", tc.fields, gotBuf.String(), tc.want)
		}
	}
}
