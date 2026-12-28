package svn

import (
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func TestParseRevision(t *testing.T) {
	tests := []struct {
		input string
		kind  RevisionKind
		want  string
	}{
		{"HEAD", RevisionHead, "HEAD"},
		{"head", RevisionHead, "HEAD"},
		{"BASE", RevisionBase, "BASE"},
		{"COMMITTED", RevisionCommitted, "COMMITTED"},
		{"PREV", RevisionPrevious, "PREV"},
		{"PREVIOUS", RevisionPrevious, "PREV"},
		{"WORKING", RevisionWorking, "WORKING"},
		{"r123", RevisionNumber, "123"},
		{"R123", RevisionNumber, "123"},
		{"123", RevisionNumber, "123"},
		{"{2024-01-01}", RevisionDate, "{2024-01-01T00:00:00Z}"},
		{"{2024-1-1}", RevisionDate, "{2024-01-01T00:00:00Z}"},
		{"{2024-1-01}", RevisionDate, "{2024-01-01T00:00:00Z}"},
		{"{2024-01-1}", RevisionDate, "{2024-01-01T00:00:00Z}"},
		{"{2024-1-1T12:30Z}", RevisionDate, "{2024-01-01T12:30:00Z}"},
		{"{2024-01-01T1:30:45Z}", RevisionDate, "{2024-01-01T01:30:45Z}"},
		{"{2024-1-1 9:30}", RevisionDate, "{2024-01-01T09:30:00Z}"},
		{"{20240101}", RevisionDate, "{2024-01-01T00:00:00Z}"},
		{"{2024-01-01T12:30}", RevisionDate, "{2024-01-01T12:30:00Z}"},
		{"{2024-01-01T12:30Z}", RevisionDate, "{2024-01-01T12:30:00Z}"},
		{"{2024-01-01T12:34:56}", RevisionDate, "{2024-01-01T12:34:56Z}"},
		{"{2024-01-01T12:34:56.123456Z}", RevisionDate, "{2024-01-01T12:34:56.123456Z}"},
		{"{2024-01-01T12:34:56,5Z}", RevisionDate, "{2024-01-01T12:34:56.5Z}"},
		{"{2024-01-01T12:34:56+02:00}", RevisionDate, "{2024-01-01T12:34:56+02:00}"},
		{"{2024-01-01T12:34:56+0200}", RevisionDate, "{2024-01-01T12:34:56+02:00}"},
		{"{2024-01-01T12:34:56-05}", RevisionDate, "{2024-01-01T12:34:56-05:00}"},
		{"{2024-01-01 12:30}", RevisionDate, "{2024-01-01T12:30:00Z}"},
		{"{2024-01-01 12:30:45.123456}", RevisionDate, "{2024-01-01T12:30:45.123456Z}"},
		{"{2024-01-01 12:30:45 +0200}", RevisionDate, "{2024-01-01T12:30:45+02:00}"},
		{"{20240101T1230Z}", RevisionDate, "{2024-01-01T12:30:00Z}"},
		{"{20240101T123045.5Z}", RevisionDate, "{2024-01-01T12:30:45.5Z}"},
		{"{2024-06-30T23:59:60Z}", RevisionDate, "{2024-07-01T00:00:00Z}"},
		{"{2024-01-01T12:30:60.5Z}", RevisionDate, "{2024-01-01T12:31:00.5Z}"},
		{"{20240101T123045+0200}", RevisionDate, "{2024-01-01T12:30:45+02:00}"},
	}
	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			got, err := ParseRevision(test.input)
			if err != nil {
				t.Fatal(err)
			}
			if got.Kind != test.kind || got.String() != test.want {
				t.Fatalf("ParseRevision(%q) = %#v (%q), want kind %v and %q", test.input, got, got, test.kind, test.want)
			}
		})
	}
}

func TestRevisionStringUnspecifiedAndUnknown(t *testing.T) {
	for _, kind := range []RevisionKind{RevisionUnspecified, 255} {
		if got := (Revision{Kind: kind}).String(); got != "" {
			t.Errorf("revision kind %d formatted as %q, want empty string", kind, got)
		}
	}
}

func TestParseRevisionRejectsInvalid(t *testing.T) {
	for _, input := range []string{
		"", "r", "-1", "1.2", "{today}", "{2024-99-99}", "{2023-02-29}",
		"{2024-01-01T}", "{2024-01-01 }", "{20240101T}", "{2024-1-1T}",
		"{2024-001-01}", "{2024-01-001}", "{20240101T130Z}",
		"{2024-01-01T1:3:45Z}", "{2024-01-01T1:30:5Z}",
		"{20240101T123045.1234567Z}", "{2024-01-01T12:30:45.1234567Z}",
		"{20240101T123045z}", "{2024-01-01T12:30:45z}",
		"{2024-01-01 12:30:45Z}", "{2024-01-01 12:30:45 +02:00}",
		"{20240101T123045+02:00}", "{2024-01-01T12:30:45+25:00}",
		"{2024-01-01T12:30:45+00:60}", "{2024-01-01T12:30:45.Z}",
		"{2024-01-01T12:30:61Z}", "{2024-02-30T23:59:60Z}",
	} {
		if _, err := ParseRevision(input); err == nil {
			t.Errorf("ParseRevision(%q) succeeded", input)
		}
	}
}

func TestParseRevisionDateParityWithApacheSVN(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip("svnadmin not installed")
	}
	if _, err := exec.LookPath("svn"); err != nil {
		t.Skip("svn not installed")
	}
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if out, err := exec.CommandContext(ctx, "svnadmin", "create", repoDir).CombinedOutput(); err != nil { //nolint:gosec // test-only invocation of local Apache svnadmin
		t.Fatalf("svnadmin create: %v: %s", err, out)
	}
	repoURL, err := svnpath.DirentToFileURL(repoDir)
	if err != nil {
		t.Fatalf("DirentToFileURL(%q): %v", repoDir, err)
	}
	cases := []struct {
		spec string
		ok   bool
	}{
		{"{2024-01-01}", true},
		{"{2024-1-1}", true},
		{"{2024-1-1T12:30Z}", true},
		{"{2024-01-01T1:30:45Z}", true},
		{"{2024-01-01 1:30}", true},
		{"{2024-01-01 12:30}", true},
		{"{2024-01-01 12:30:45.123456}", true},
		{"{2024-01-01 12:30:45 +0200}", true},
		{"{2024-01-01T12:30}", true},
		{"{2024-01-01T12:30:45,5Z}", true},
		{"{20240101}", true},
		{"{20240101T123045Z}", true},
		{"{20240101T123045.123456Z}", true},
		{"{2024-06-30T23:59:60Z}", true},
		{"{2024-01-01T12:30:60Z}", true},
		{"{2024-01-01T12:30:61Z}", false},
		{"{2024-02-30T23:59:60Z}", false},
		{"{2024-01-01T}", false},
		{"{2024-1-1T}", false},
		{"{2024-01-01 }", false},
		{"{2024-001-01}", false},
		{"{20240101T130Z}", false},
		{"{2024-01-01T1:3:45Z}", false},
		{"{2024-01-01T1:30:5Z}", false},
		{"{20240101T123045.1234567Z}", false},
		{"{2024-01-01T12:30:45.1234567Z}", false},
		{"{20240101T123045z}", false},
		{"{2024-01-01T12:30:45z}", false},
		{"{2024-01-01 12:30:45Z}", false},
		{"{2024-01-01 12:30:45 +02:00}", false},
	}
	for _, tc := range cases {
		_, goErr := ParseRevision(tc.spec)
		svnErr := exec.CommandContext(ctx, "svn", "log", "-r", tc.spec, repoURL).Run() //nolint:gosec // test-only invocation of local Apache svn CLI
		if (goErr == nil) != tc.ok || (svnErr == nil) != tc.ok {
			t.Fatalf("spec %q: goErr=%v svnErr=%v, want ok=%v", tc.spec, goErr, svnErr, tc.ok)
		}
	}
}

func TestParseRevisionRange(t *testing.T) {
	tests := map[string]string{
		"1":                                   "1",
		"1:HEAD":                              "1:HEAD",
		"HEAD:1":                              "HEAD:1",
		"{2024-01-01T12:30:00Z}:COMMITTED":    "{2024-01-01T12:30:00Z}:COMMITTED",
		"{2024-01-01T12:30:00Z}:{2024-02-01}": "{2024-01-01T12:30:00Z}:{2024-02-01T00:00:00Z}",
	}
	for input, want := range tests {
		got, err := ParseRevisionRange(input)
		if err != nil {
			t.Fatalf("ParseRevisionRange(%q): %v", input, err)
		}
		if got.String() != want {
			t.Errorf("ParseRevisionRange(%q) = %q, want %q", input, got, want)
		}
	}
	// Stray closing brace must not push brace depth negative and hide the real separator.
	if idx := revisionRangeSeparator("}:HEAD"); idx != 1 {
		t.Errorf("revisionRangeSeparator('}:HEAD') = %d, want 1", idx)
	}
	if _, err := ParseRevisionRange("}{2024-01-01}:HEAD"); err == nil {
		t.Error("ParseRevisionRange with stray '}' succeeded unexpectedly")
	}
}

func TestDepthRoundTrip(t *testing.T) {
	for _, want := range []Depth{DepthUnknown, DepthExclude, DepthEmpty, DepthFiles, DepthImmediates, DepthInfinity} {
		got, err := ParseDepth(want.String())
		if err != nil || got != want {
			t.Fatalf("ParseDepth(%q) = %v, %v", want, got, err)
		}
	}
}

func TestRevisionDateComparisonSupportsComparableRevision(t *testing.T) {
	date := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	first := Revision{Kind: RevisionDate, Date: date}
	second := Revision{Kind: RevisionDate, Date: date}
	if first != second {
		t.Fatal("equal date revisions differ")
	}
}

func FuzzParseRevisionRange(f *testing.F) {
	for _, seed := range []string{
		"", "0", "1", "HEAD", "BASE", "COMMITTED", "PREV", "WORKING",
		"1:2", "HEAD:1", "{2024-01-01}:{2024-01-02}", "{2024-01-01T12:34:56Z}:HEAD",
		"}:HEAD", "}{2024-01-01}:HEAD", "-1", "99999999999999999999999", "a:b:c", "\x00",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 256 {
			return
		}
		if rev, err := ParseRevision(input); err == nil {
			if rev2, err2 := ParseRevision(rev.String()); err2 == nil && rev2.Kind != rev.Kind {
				t.Fatalf("ParseRevision(%q) -> %q changed kind: %v vs %v", input, rev.String(), rev.Kind, rev2.Kind)
			}
		}
		if rr, err := ParseRevisionRange(input); err == nil {
			if rr2, err2 := ParseRevisionRange(rr.String()); err2 == nil && (rr2.Start.Kind != rr.Start.Kind || rr2.End.Kind != rr.End.Kind) {
				t.Fatalf("ParseRevisionRange(%q) -> %q changed kinds: %+v vs %+v", input, rr.String(), rr, rr2)
			}
		}
	})
}
