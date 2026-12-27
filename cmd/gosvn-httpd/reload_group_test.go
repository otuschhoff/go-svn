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

	content := strings.Join([]string{
		"# comment with trailing backslash \\",
		"devs: alice \\",
		"  bob \"charlie smith\" \"d\\\"quote\"",
		"devs: dave\r",
		"   ",
		"no_colon_line",
		": empty_group_name",
		"trailing_cont: eve \\",
	}, "\n")
	if err := os.WriteFile(groupFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	groups, err := loadParsedGroupFile(groupFile)
	if err != nil {
		t.Fatalf("loadParsedGroupFile: %v", err)
	}
	for _, want := range []string{"alice", "bob", "charlie smith", `d"quote`, "dave"} {
		if _, ok := groups["devs"][want]; !ok {
			t.Fatalf("missing member %q in devs: %#v", want, groups["devs"])
		}
	}
	if _, ok := groups["trailing_cont"]["eve"]; !ok {
		t.Fatalf("missing member eve in trailing_cont: %#v", groups["trailing_cont"])
	}
	if _, hasEmpty := groups[""]; hasEmpty {
		t.Fatal("empty group name unexpectedly accepted")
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
