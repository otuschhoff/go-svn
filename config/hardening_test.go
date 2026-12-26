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

func TestDocumentSetInsertsIntoExistingNonFinalSection(t *testing.T) {
	t.Parallel()
	doc, err := Parse(strings.NewReader("[auth]\na = 1\n[helpers]\nh = 2"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Set("auth", "b", "2")
	doc.Set("helpers", "i", "3")

	var buf bytes.Buffer
	if err = doc.Write(&buf); err != nil {
		t.Fatal(err)
	}
	reparsed, err := Parse(&buf)
	if err != nil {
		t.Fatalf("reparse written config failed: %v\n%s", err, buf.String())
	}
	if got := reparsed.Get("auth", "b", ""); got != "2" {
		t.Fatalf("auth/b = %q, want %q\n%s", got, "2", buf.String())
	}
	if _, ok := reparsed.Lookup("helpers", "b"); ok {
		t.Fatalf("auth/b leaked into helpers section:\n%s", buf.String())
	}
	if got := reparsed.Get("helpers", "i", ""); got != "3" {
		t.Fatalf("helpers/i = %q, want %q\n%s", got, "3", buf.String())
	}
}

func TestApplyOverridePreservesAutoPropsGlobKeysInMemoryOnly(t *testing.T) {
	t.Parallel()
	cfg := New()
	const rule = "svn:eol-style=native"
	patterns := []string{"[ab]*.txt", "file:*.txt"}
	for _, pattern := range patterns {
		if err := cfg.ApplyOverride("config:auto-props:" + pattern + "=" + rule); err != nil {
			t.Fatalf("ApplyOverride(auto-props %q) = %v, want nil", pattern, err)
		}
	}
	autoProps := cfg.File("config").Section("auto-props")
	for _, pattern := range patterns {
		if got := autoProps[pattern]; got != rule {
			t.Fatalf("auto-props[%q] = %q, want %q", pattern, got, rule)
		}
	}
	// Serializing the document must not emit non-INI auto-props globs into INI lines.
	var buf bytes.Buffer
	if err := cfg.Save(&buf); err != nil {
		t.Fatal(err)
	}
	for _, pattern := range patterns {
		if strings.Contains(buf.String(), pattern) {
			t.Fatalf("in-memory auto-props glob %q leaked into serialized INI:\n%s", pattern, buf.String())
		}
	}
	if _, err := Parse(&buf); err != nil {
		t.Fatalf("reparse serialized config failed: %v\n%s", err, buf.String())
	}
}
