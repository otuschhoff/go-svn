package config

import (
	"bytes"
	"strings"
	"testing"
)

func TestDocumentSetMultilineAndInjectionGuards(t *testing.T) {
	t.Parallel()
	doc, err := Parse(strings.NewReader("[auth]\nstore-passwords = yes\n"))
	if err != nil {
		t.Fatal(err)
	}
	// Multi-line values must format as INI continuation lines so Write -> Parse round-trips.
	doc.Set("miscellany", "global-ignores", "*.o\n*.pyc\r\n*.tmp")
	// Invalid section/option names with INI delimiters must be ignored rather than corrupting output.
	doc.Set("evil]\n[injected", "k", "v")
	doc.Set("auth", "bad=name", "v")
	doc.Set("auth", "bad:name", "v")

	var buf bytes.Buffer
	if err = doc.Write(&buf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "[injected]") {
		t.Fatalf("INI section injection leaked into output:\n%s", buf.String())
	}
	reparsed, err := Parse(&buf)
	if err != nil {
		t.Fatalf("reparse written config failed: %v\n%s", err, buf.String())
	}
	if got := reparsed.Get("miscellany", "global-ignores", ""); got != "*.o *.pyc *.tmp" {
		t.Fatalf("reparsed global-ignores = %q, want %q", got, "*.o *.pyc *.tmp")
	}
	if _, ok := reparsed.Lookup("auth", "bad=name"); ok {
		t.Fatal("invalid option name was stored")
	}
}

func TestApplyOverrideRejectsINIDelimiters(t *testing.T) {
	t.Parallel()
	cfg := New()
	for _, bad := range []string{
		"config:sec]\n[evil:opt=val",
		"config:auth:bad:opt=val",
		"config:auth:bad opt=val",
		"config::opt=val",
	} {
		if err := cfg.ApplyOverride(bad); err == nil {
			t.Errorf("ApplyOverride(%q) succeeded, want error", bad)
		}
	}
}
