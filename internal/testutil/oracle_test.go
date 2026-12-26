package testutil

import (
	"strings"
	"testing"
)

func TestExtractSVNErrorCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		stderr string
		want   string
	}{
		{"empty", "", ""},
		{"no_code", "some warning without code\n", ""},
		{"single_code", "svn: E160024: resource out of date\n", "E160024"},
		{"multi_line_first_wins", "svn: E175002: Commit failed\nsvn: E160024: out of date\n", "E175002"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ExtractSVNErrorCode(tc.stderr); got != tc.want {
				t.Fatalf("ExtractSVNErrorCode(%q) = %q, want %q", tc.stderr, got, tc.want)
			}
		})
	}
}

func TestCommandTranscriptFormatting(t *testing.T) {
	t.Parallel()
	var tr CommandTranscript
	tr.Record("alice", []string{"co", "<URL>", "wc"}, 0, "")
	tr.Record("bob", []string{"lock", "wc/a"}, 1, "svn: E160035: Path '/a' is already locked\n")
	tr.Record("", []string{"status", "-u"}, 0, "")
	tr.Record("", []string{"ci", "-m", "commit apache wc with gosvn", "wc/my file.txt"}, 0, "")
	tr.Record("", []string{"propset", "svn:ignore", "", "wc"}, 0, "")
	tr.Record("", []string{"ci", "-m", "it's a test"}, 0, "")

	got := tr.String()
	for _, want := range []string{
		"01 [alice] svn co '<URL>' wc -> exit=0\n",
		"02 [bob] svn lock wc/a -> exit=1 (E160035)\n",
		"03 svn status -u -> exit=0\n",
		"04 svn ci -m 'commit apache wc with gosvn' 'wc/my file.txt' -> exit=0\n",
		"05 svn propset svn:ignore '' wc -> exit=0\n",
		"06 svn ci -m 'it'\\''s a test' -> exit=0\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("transcript missing %q:\n%s", want, got)
		}
	}
}
