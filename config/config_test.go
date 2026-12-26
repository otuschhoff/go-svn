package config

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDocumentCloneNilSafe(t *testing.T) {
	t.Parallel()
	var doc *Document
	cloned := doc.clone()
	if cloned == nil {
		t.Fatal("nil Document.clone() returned nil")
	}
	if _, ok := cloned.Lookup("section", "key"); ok {
		t.Fatal("expected empty lookup on cloned nil Document")
	}
}

func TestLookup(t *testing.T) {
	document, err := Parse(strings.NewReader("[DEFAULT]\nkey = inherited\n[section]\nempty =\n"))
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := document.Lookup("section", "KEY"); !ok || value != "inherited" {
		t.Fatalf("DEFAULT lookup = (%q, %v)", value, ok)
	}
	if value, ok := document.Lookup("section", "empty"); !ok || value != "" {
		t.Fatalf("empty lookup = (%q, %v)", value, ok)
	}
	if value, ok := document.Lookup("section", "missing"); ok || value != "" {
		t.Fatalf("missing lookup = (%q, %v)", value, ok)
	}
}

func TestParsePreservesAndExpands(t *testing.T) {
	input := "# comment\n[DEFAULT]\nWho = world\n[Section]\nBase = earth\nGreeting = hello %(who)s\nLong = first\n  second\n"
	document, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if got := document.Get("SECTION", "greeting", ""); got != "hello world" {
		t.Fatalf("greeting = %q", got)
	}
	if got := document.Get("section", "long", ""); got != "first second" {
		t.Fatalf("long = %q", got)
	}
	var unchanged bytes.Buffer
	if err := document.Write(&unchanged); err != nil {
		t.Fatal(err)
	}
	if unchanged.String() != input {
		t.Fatalf("round trip = %q, want %q", unchanged.String(), input)
	}
	document.Set("section", "base", "earth")
	var output bytes.Buffer
	if err := document.Write(&output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "# comment\n") || !strings.Contains(output.String(), "Base = earth\n") {
		t.Fatalf("output = %q", output.String())
	}
}

func TestSetReplacesLastMultilineOption(t *testing.T) {
	document, err := Parse(strings.NewReader("[x]\na = first\n  line\nA: last\n  another\n  line\n# end\n"))
	if err != nil {
		t.Fatal(err)
	}
	document.Set("X", "a", "new")
	var output strings.Builder
	if err := document.Write(&output); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "[x]\na = first\n  line\nA: new\n# end\n"; got != want {
		t.Fatalf("Write = %q, want %q", got, want)
	}
}

func TestParseRejectsIndentedSyntaxAndCollapsesCycles(t *testing.T) {
	for _, input := range []string{" [section]\n", "[section]\n  orphan\n", " [# comment]\n"} {
		if _, err := Parse(strings.NewReader(input)); err == nil {
			t.Errorf("Parse(%q) succeeded", input)
		}
	}
	document, err := Parse(strings.NewReader("[section]\na = %(b)s\nb = %(a)s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := document.Get("section", "a", "fallback"); got != "" {
		t.Fatalf("cycle = %q", got)
	}
}

func TestParsePreservesLineEndingsBOMAndFinalLine(t *testing.T) {
	input := "\ufeff[section] ignored\r\nvalue = first\r\n  second"
	document, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if got := document.Get("section", "value", ""); got != "first second" {
		t.Fatalf("value = %q", got)
	}
	var output bytes.Buffer
	if err := document.Write(&output); err != nil {
		t.Fatal(err)
	}
	if output.String() != input {
		t.Fatalf("round trip = %q, want %q", output.String(), input)
	}
	if _, err := Parse(strings.NewReader("[section]\nbad name = value\n")); err == nil {
		t.Fatal("option name containing whitespace was accepted")
	}
}

func TestTypedGettersAndOverrides(t *testing.T) {
	config := New()
	config.File("config").Set("x", "bool", "on")
	config.File("config").Set("x", "int", "42")
	if got, err := config.GetBool("x", "bool", false); err != nil || !got {
		t.Fatalf("bool = %v, %v", got, err)
	}
	if got, err := config.GetInt("x", "int", 0); err != nil || got != 42 {
		t.Fatalf("int = %v, %v", got, err)
	}
	if err := config.ApplyOverride("config:x:int=7"); err != nil {
		t.Fatal(err)
	}
	if got, _ := config.GetInt("x", "int", 0); got != 7 {
		t.Fatalf("override = %d", got)
	}
}

func TestServerGroups(t *testing.T) {
	config := New()
	servers := config.File("servers")
	servers.Set("groups", "corp", "*.example.com, exact.test")
	servers.Set("groups", "pattern", "svn?.internal.[cl]an")
	servers.Set("corp", "http-timeout", "30")
	if got := config.ServerGroups("svn.example.com"); len(got) != 1 || got[0] != "corp" {
		t.Fatalf("groups = %v", got)
	}
	if got := config.ServerOption("svn.example.com", "http-timeout", "5"); got != "30" {
		t.Fatalf("timeout = %q", got)
	}
	if got := config.ServerGroups("example.com"); len(got) != 0 {
		t.Fatalf("apex groups = %v", got)
	}
	if got := config.ServerGroups("svn1.internal.lan"); len(got) != 1 || got[0] != "pattern" {
		t.Fatalf("glob groups = %v", got)
	}
}

func TestLoadConfigDirectory(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "config"), []byte("[miscellany]\nenable-auto-props = yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "servers"), []byte("[global]\nhttp-timeout = 12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if value, _ := loaded.GetBool("miscellany", "enable-auto-props", false); !value {
		t.Fatal("config was not loaded")
	}
	if got := loaded.GetFile("servers", "global", "http-timeout", ""); got != "12" {
		t.Fatalf("server timeout = %q", got)
	}
}

func TestDefaultTemplatesParse(t *testing.T) {
	for _, value := range []string{DefaultConfig, DefaultServers} {
		if _, err := Parse(strings.NewReader(value)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestParseReferenceTemplates(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	t.Setenv("LANG", "C")
	svnPath, err := exec.LookPath("svn")
	if err != nil {
		t.Skip("svn executable is unavailable")
	}
	directory := t.TempDir()
	if output, err := exec.Command(svnPath, "--config-dir", directory, "help").CombinedOutput(); err != nil { //nolint:gosec // Fixed svn command resolved by LookPath, with a test temp directory.
		t.Fatalf("generate reference templates: %v\n%s", err, output)
	}
	for _, name := range []string{"config", "servers"} {
		file, err := os.Open(filepath.Join(directory, name)) //nolint:gosec // Both reference filenames are fixed under t.TempDir().
		if err != nil {
			t.Fatal(err)
		}
		_, parseErr := Parse(file)
		closeErr := file.Close()
		if parseErr != nil {
			t.Fatalf("parse reference %s: %v", name, parseErr)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte("[section]\nname = value\n"))
	f.Add([]byte("# comment\n[one]\nx: y\\\nz\n"))
	f.Fuzz(func(_ *testing.T, data []byte) { _, _ = Parse(bytes.NewReader(data)) })
}

func TestExpandMemoizesDAGAndCapsAmplification(t *testing.T) {
	t.Parallel()
	// Shared DAG within maxExpandedBytes evaluates in linear time via memoization.
	dag := "[s]\na0 = x\na1 = %(a0)s%(a0)s\na2 = %(a1)s%(a1)s\na3 = %(a2)s%(a2)s\n"
	doc, err := Parse(strings.NewReader(dag))
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Get("s", "a3", "fallback"); got != "xxxxxxxx" {
		t.Fatalf("DAG expansion = %q, want 8 x's", got)
	}

	// 12-level 10x amplification (~10^13 bytes) must abort cleanly at maxExpandedBytes.
	var bomb strings.Builder
	bomb.WriteString("[s]\nb0 = 0123456789\n")
	for i := 1; i <= 12; i++ {
		prev := "%(b" + string(rune('0'+(i-1)/10))
		if i-1 < 10 {
			prev = "%(b" + string(rune('0'+i-1)) + ")s"
		} else {
			prev += string(rune('0'+(i-1)%10)) + ")s"
		}
		cur := "b"
		if i >= 10 {
			cur += string(rune('0' + i/10))
		}
		cur += string(rune('0' + i%10))
		bomb.WriteString(cur + " = " + strings.Repeat(prev, 10) + "\n")
	}
	bombDoc, err := Parse(strings.NewReader(bomb.String()))
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := bombDoc.Lookup("s", "b12"); !ok || got != "" {
		t.Fatalf("oversized expansion = (%q, %t), want (\"\", true)", got, ok)
	}
}

func TestConfigHardeningEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("nil receivers, nil reader/writer, and zero-value Document are safe", func(t *testing.T) {
		if _, err := Parse(nil); !errors.Is(err, errNilReader) {
			t.Fatalf("Parse(nil) = %v, want errNilReader", err)
		}
		var nilCfg *Config
		if nilCfg.Directory() != "" || nilCfg.File("config") != nil || nilCfg.Get("auth", "x", "fb") != "fb" ||
			nilCfg.ServerGroups("host") != nil || nilCfg.ServerOption("host", "opt", "fb") != "fb" {
			t.Fatal("nil Config accessor returned unexpected value")
		}
		if err := nilCfg.ApplyOverride("config:auth:x=1"); !errors.Is(err, errNilDocument) {
			t.Fatalf("nil Config.ApplyOverride = %v, want errNilDocument", err)
		}
		if err := nilCfg.Save(&bytes.Buffer{}); !errors.Is(err, errNilDocument) {
			t.Fatalf("nil Config.Save = %v, want errNilDocument", err)
		}

		var nilDoc *Document
		if len(nilDoc.Section("auth")) != 0 {
			t.Fatal("nil Document.Section should be empty")
		}
		if _, ok := nilDoc.Lookup("auth", "x"); ok {
			t.Fatal("nil Document.Lookup should be false")
		}
		nilDoc.Set("auth", "x", "1")
		if err := nilDoc.Write(&bytes.Buffer{}); !errors.Is(err, errNilDocument) {
			t.Fatalf("nil Document.Write = %v, want errNilDocument", err)
		}

		zeroDoc := &Document{}
		zeroDoc.Set("auth", "x", "1")
		if got := zeroDoc.Get("auth", "x", ""); got != "1" {
			t.Fatalf("zero-value Document.Set/Get = %q, want 1", got)
		}
		if err := zeroDoc.Write(nil); !errors.Is(err, errNilWriter) {
			t.Fatalf("Document.Write(nil) = %v, want errNilWriter", err)
		}
	})

	t.Run("ApplyOverride rejects empty section or option", func(t *testing.T) {
		cfg := New()
		for _, bad := range []string{"config::opt=val", "config:auth:=val", "config:auth:bad opt=val"} {
			if err := cfg.ApplyOverride(bad); err == nil {
				t.Errorf("ApplyOverride(%q) succeeded, want error", bad)
			}
		}
	})

	t.Run("ParseBool and GetInt treat whitespace-only as empty", func(t *testing.T) {
		if got, err := ParseBool("   ", true); err != nil || !got {
			t.Fatalf("ParseBool('   ', true) = (%v, %v), want (true, nil)", got, err)
		}
		cfg := New()
		cfg.File("config").Set("miscellany", "num", "  \t ")
		if got, err := cfg.GetInt("miscellany", "num", 42); err != nil || got != 42 {
			t.Fatalf("GetInt whitespace = (%d, %v), want (42, nil)", got, err)
		}
	})

	t.Run("empty pattern in servers groups does not match empty host", func(t *testing.T) {
		cfg := New()
		doc, err := Parse(strings.NewReader("[groups]\ng = a.example, , b.example\n[g]\nhttp-timeout = 99\n[global]\nhttp-timeout = 10\n"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.files["servers"] = doc
		if got := cfg.ServerOption("", "http-timeout", "0"); got != "10" {
			t.Fatalf("ServerOption('') = %q, want global '10'", got)
		}
		if got := cfg.ServerOption("b.example", "http-timeout", "0"); got != "99" {
			t.Fatalf("ServerOption('b.example') = %q, want group '99'", got)
		}
	})

	t.Run("Load rejects non-regular config file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "config"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir); !errors.Is(err, errConfigNotRegular) {
			t.Fatalf("Load(dir-as-config) = %v, want errConfigNotRegular", err)
		}
	})
}
