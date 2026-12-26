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
	// Invalid section/option names with INI delimiters, comment/section prefixes,
	// or boundary line breaks must be ignored rather than corrupting or updating config.
	doc.Set("evil]\n[injected", "k", "v")
	doc.Set("auth", "bad=name", "v")
	doc.Set("auth", "bad:name", "v")
	doc.Set("auth", "[injected]", "v")
	doc.Set("auth", "#comment", "v")
	doc.Set("auth", ";semicolon", "v")
	doc.Set("\nauth", "store-passwords", "no")
	doc.Set("auth\r\n", "store-passwords", "no")
	doc.Set("auth", "store-passwords\n", "no")
	doc.Set("auth", "\rstore-passwords", "no")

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
	if got := reparsed.Get("auth", "store-passwords", ""); got != "yes" {
		t.Fatalf("store-passwords = %q, want %q unchanged", got, "yes")
	}
	if got := reparsed.Get("miscellany", "global-ignores", ""); got != "*.o *.pyc *.tmp" {
		t.Fatalf("reparsed global-ignores = %q, want %q", got, "*.o *.pyc *.tmp")
	}
	for _, invalidOpt := range []string{"bad=name", "bad:name", "[injected]", "#comment", ";semicolon"} {
		if _, ok := reparsed.Lookup("auth", invalidOpt); ok {
			t.Fatalf("invalid option name %q was stored", invalidOpt)
		}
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
		"config:auth:[injected]=val",
		"config:auth:#comment=val",
		"config:auth:;semi=val",
		"config:\nauth:store-passwords=no",
		"config:auth\r:store-passwords=no",
		"config:auth:store-passwords\n=no",
		"\nconfig:auth:store-passwords=no",
	} {
		if err := cfg.ApplyOverride(bad); err == nil {
			t.Errorf("ApplyOverride(%q) succeeded, want error", bad)
		}
	}
}
