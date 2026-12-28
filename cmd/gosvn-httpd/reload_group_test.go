package main

import (
	"crypto/sha256"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestApacheGroupFileContinuationsQuotesMergingAndNULRejection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	groupFile := filepath.Join(dir, "groups")

	// Test all 4 Apache httpd ap_cfg_getline_core / ap_getword_conf invariants:
	// 1. A '#' comment line ending with '\' continues onto the next physical line,
	//    commenting out the continued line ("devs: mallory_from_comment_cont").
	// 2. Continued lines concatenate without inserting synthetic whitespace
	//    ("spl\" + "\n" + "ituser" -> "splituser", NOT "spl" and "ituser").
	// 3. Even-backslash line endings ("double_bs: lead\\" + "\n" + " next") still
	//    continue (stripping only the single final '\'), whereas a trailing '\' at
	//    EOF without a newline ("eof_no_nl: literal\\") is preserved verbatim.
	// 4. Backslashes before characters other than '\' or the active quote are
	//    preserved ("\"DOMAIN\\alice\"", "'DOMAIN\\bob'", "'o\\'connor'").
	content := strings.Join([]string{
		"# disabled \\",
		"devs: mallory_from_comment_cont",
		"devs: spl\\",
		"ituser \\",
		"  bob \"charlie smith\" \"d\\\"quote\" \"DOMAIN\\alice\" 'DOMAIN\\bob' 'o\\'connor' unquoted\\\\bs",
		"devs: dave\r",
		"double_bs: lead\\\\",
		" next",
		"blank_cont: al\\\\",
		"",
		"ice cr\\\\\r",
		"\r",
		"lf",
		"   ",
		"no_colon_line",
		": empty_group_name",
		"eof_no_nl: literal\\",
	}, "\n") // Note: no trailing '\n' after "eof_no_nl: literal\"!
	if err := os.WriteFile(groupFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	groups, err := loadParsedGroupFile(groupFile)
	if err != nil {
		t.Fatalf("loadParsedGroupFile: %v", err)
	}
	for _, want := range []string{
		"splituser", "bob", "charlie smith", `d"quote`,
		`DOMAIN\alice`, `DOMAIN\bob`, `o'connor`, `unquoted\bs`, "dave",
	} {
		if _, ok := groups["devs"][want]; !ok {
			t.Fatalf("missing member %q in devs: %#v", want, groups["devs"])
		}
	}
	for _, unwanted := range []string{"mallory_from_comment_cont", "spl", "ituser"} {
		if _, bad := groups["devs"][unwanted]; bad {
			t.Fatalf("unintended member %q granted in devs: %#v", unwanted, groups["devs"])
		}
	}
	for _, want := range []string{`lead\`, "next"} {
		if _, ok := groups["double_bs"][want]; !ok {
			t.Fatalf("missing member %q in double_bs: %#v", want, groups["double_bs"])
		}
	}
	for _, want := range []string{"alice", "crlf"} {
		if _, ok := groups["blank_cont"][want]; !ok {
			t.Fatalf("missing blank-line-continued member %q in blank_cont: %#v", want, groups["blank_cont"])
		}
	}
	if _, bad := groups["blank_cont"][`al\`]; bad {
		t.Fatalf("blank-line continuation left unconsumed backslash: %#v", groups["blank_cont"])
	}
	if _, ok := groups["eof_no_nl"][`literal\`]; !ok {
		t.Fatalf("EOF backslash without newline not preserved: %#v", groups["eof_no_nl"])
	}
	if _, hasEmpty := groups[""]; hasEmpty {
		t.Fatal("empty group name unexpectedly accepted")
	}

	// Many blank lines following a single backslash comment must stream in O(1)
	// scratch space without retaining per-line slices.
	manyBlank := "# cont \\\n\n" + strings.Repeat("\n", 100_000) + "ops: zoe\n"
	parsedBlank, _, err := parseApacheGroupBytes([]byte(manyBlank))
	if err != nil {
		t.Fatalf("parseApacheGroupBytes(manyBlank): %v", err)
	}
	if _, ok := parsedBlank["ops"]["zoe"]; !ok {
		t.Fatalf("missing zoe after blank lines: %#v", parsedBlank)
	}

	// Binary/NUL-containing group files must be rejected cleanly, and reloading
	// over a previously valid group file must retain the last-known-good groups.
	nulFile := filepath.Join(dir, "bad-nul-groups")
	if err := os.WriteFile(nulFile, []byte("devs: alice\x00bob\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadParsedGroupFile(nulFile); err == nil {
		t.Fatal("expected NUL byte in group file to return error")
	}

	reloaderPath := filepath.Join(dir, "live-groups")
	if err := os.WriteFile(reloaderPath, []byte("devs: alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loader := &groupReloader{filePath: reloaderPath}
	if !loader.member("devs", "alice") {
		t.Fatal("initial group load rejected alice")
	}
	if err := os.WriteFile(reloaderPath, []byte("devs: mallory\x00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(passwordReloadInterval + 50*time.Millisecond)
	if !loader.member("devs", "alice") || loader.member("devs", "mallory") {
		t.Fatal("corrupted NUL reload did not preserve last-known-good groups")
	}

	// Nil receiver / empty args fail closed without panicking.
	var nilPw *passwordReloader
	var nilGrp *groupReloader
	if nilPw.check("alice", "pw") || nilGrp.member("devs", "alice") || loader.member("", "alice") || loader.member("devs", "") {
		t.Fatal("nil reloader or empty group/user unexpectedly succeeded")
	}
}

func TestFileReloaderCoalescesConcurrentRefreshesAndSanitizesLogs(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	// Verify CWE-117 control/ANSI sanitization in logReloadFailure.
	logReloadFailure("password", "passwords", errors.New("open bad\x1b[31m\r\nforged"))
	gotLog := logged.String()
	if !strings.Contains(gotLog, "password file not reloaded, the previous passwords stay valid: open bad?[31m??forged") {
		t.Fatalf("unexpected sanitized reload log: %q", gotLog)
	}
	if strings.ContainsAny(strings.TrimSuffix(gotLog, "\n"), "\x1b\r\n") {
		t.Fatalf("reload log leaked control characters: %q", gotLog)
	}

	// Concurrent cold-start callers on fileReloader must coalesce into 1 parse.
	dir := t.TempDir()
	path := filepath.Join(dir, "data")
	if err := os.WriteFile(path, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	var r fileReloader[string]
	var parses atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			<-start
			val, ok := r.load(path, "test", "values", func(b []byte, _ [sha256.Size]byte) (string, error) {
				parses.Add(1)
				time.Sleep(15 * time.Millisecond)
				return string(b), nil
			})
			if !ok || val != "v1" {
				t.Errorf("got (%q, %v), want (\"v1\", true)", val, ok)
			}
		})
	}
	close(start)
	wg.Wait()
	if got := parses.Load(); got != 1 {
		t.Fatalf("concurrent cold-start parse count = %d, want 1", got)
	}
}
