package testutil

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

var reOracleSVNErrorCode = regexp.MustCompile(`svn: E(\d{6}):`)

// ExtractSVNErrorCode extracts the first Apache SVN error code (e.g. "E160024")
// from an svn CLI stderr transcript, or "" if none is present.
func ExtractSVNErrorCode(stderr string) string {
	if m := reOracleSVNErrorCode.FindStringSubmatch(stderr); len(m) == 2 {
		return "E" + m[1]
	}
	return ""
}

// DumpRepoCanonical runs `svnadmin dump -q` on repoPath and returns its
// semantic, order-insensitive canonical representation via CanonicalizeDumpStream.
func DumpRepoCanonical(t testing.TB, repoPath string) string {
	t.Helper()
	svnadmin := RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	out, err := exec.CommandContext(t.Context(), svnadmin, "dump", "-q", repoPath).CombinedOutput() //nolint:gosec // integration test invokes local svnadmin
	if err != nil {
		t.Fatalf("svnadmin dump %s: %v\n%s", repoPath, err, out)
	}
	canonical, err := CanonicalizeDumpStream(out)
	if err != nil {
		t.Fatalf("canonicalize dump %s: %v", repoPath, err)
	}
	return canonical
}

// AssertEquivalentRepoDumps asserts that two SVN repositories have semantically
// equivalent canonical dump streams, reporting a compact line diff on mismatch.
func AssertEquivalentRepoDumps(t testing.TB, wantLabel, wantRepo, gotLabel, gotRepo string) {
	t.Helper()
	want := DumpRepoCanonical(t, wantRepo)
	got := DumpRepoCanonical(t, gotRepo)
	if want != got {
		t.Fatalf("canonical repository dumps diverged:\n%s", DiffLines(wantLabel, want, gotLabel, got))
	}
}

// CommandStep records a single CLI invocation in a differential oracle run so
// failures can emit a copy-pasteable reproduction transcript.
type CommandStep struct {
	User     string
	Args     []string
	ExitCode int
	ErrCode  string
}

// CommandTranscript accumulates CLI steps during a stateful or randomized
// differential test.
type CommandTranscript struct {
	Steps []CommandStep
}

// Record appends one executed command step to the transcript.
func (tr *CommandTranscript) Record(user string, args []string, exitCode int, stderr string) {
	copied := make([]string, len(args))
	copy(copied, args)
	tr.Steps = append(tr.Steps, CommandStep{
		User:     user,
		Args:     copied,
		ExitCode: exitCode,
		ErrCode:  ExtractSVNErrorCode(stderr),
	})
}

// String renders the recorded steps as a numbered, POSIX-shell-replayable transcript.
func (tr *CommandTranscript) String() string {
	var b strings.Builder
	for i, s := range tr.Steps {
		if s.User != "" {
			fmt.Fprintf(&b, "%02d [%s] svn", i+1, s.User)
		} else {
			fmt.Fprintf(&b, "%02d svn", i+1)
		}
		for _, arg := range s.Args {
			b.WriteByte(' ')
			writeShellArg(&b, arg)
		}
		fmt.Fprintf(&b, " -> exit=%d", s.ExitCode)
		if s.ErrCode != "" {
			fmt.Fprintf(&b, " (%s)", s.ErrCode)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// writeShellArg writes arg as a single POSIX shell token, leaving simple
// identifier/flag/path tokens unquoted and single-quoting everything else.
func writeShellArg(b *strings.Builder, arg string) {
	if arg == "" {
		b.WriteString("''")
		return
	}
	safe := true
	for i := range len(arg) {
		c := arg[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') &&
			c != '-' && c != '_' && c != '.' && c != '/' && c != ':' && c != '=' && c != '@' && c != '+' && c != ',' {
			safe = false
			break
		}
	}
	if safe {
		b.WriteString(arg)
		return
	}
	b.WriteByte('\'')
	for i := range len(arg) {
		if arg[i] == '\'' {
			b.WriteString(`'\''`)
		} else {
			b.WriteByte(arg[i])
		}
	}
	b.WriteByte('\'')
}
