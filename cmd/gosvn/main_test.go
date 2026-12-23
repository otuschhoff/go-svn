package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func TestHelpAndVersion(t *testing.T) {
	old := os.Args[0]
	os.Args[0] = filepath.Join("bin", "custom.exe")
	defer func() { os.Args[0] = old }()
	dir := t.TempDir()
	const plaintext = "--config-option=servers:global:store-plaintext-passwords=yes"
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"help"}, "usage: custom <subcommand>"},
		{[]string{"--help"}, "   blame (praise, annotate, ann)\n"},
		{[]string{"help", "log", "sw"}, "options.)\n\nswitch (sw):"},
		{[]string{"help", "-v", "ann"}, "Global options:\n  --username ARG"},
		{[]string{"help", "auth"}, "usage: 1. custom auth"},
		{[]string{"help", "version"}, "usage: custom --version"},
		{[]string{"--version"}, "custom, version 0.2.1 ("},
		{[]string{"--version"}, "\n* ra_serf : "},
		{[]string{"--version", "--verbose"}, "System information:\n\n* running on "},
		{[]string{"--version", plaintext, "--config-option=config:auth:store-passwords=no"}, "* Plaintext cache in " + dir},
	} {
		var stdout, stderr bytes.Buffer
		args := append([]string{"--config-dir", dir}, test.args...)
		if code := run(t.Context(), args, nil, &stdout, &stderr); code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), test.want) || strings.Contains(stdout.String(), "WARNING:") {
			t.Errorf("%v: code=%d stderr=%q want %q, stdout=%.90q", test.args, code, stderr.String(), test.want, stdout.String())
		}
	}
	var out, stderr bytes.Buffer
	if code := run(t.Context(), nil, nil, &out, &stderr); code != 1 || out.Len() != 0 || stderr.String() != "Type 'custom help' for usage.\n" {
		t.Errorf("no args: %d %q %q", code, out.String(), stderr.String())
	}
	if got := runCLI(t, "--version", "--quiet", plaintext); got != buildinfo.String()+"\n" {
		t.Errorf("quiet: %q", got)
	}
	if runtime.GOOS != "windows" {
		if got := runCLI(t, "--config-dir", dir, "--version", plaintext); !strings.Contains(got, "\n\nWARNING: Plaintext password storage is enabled!\n\nSupported working copy") {
			t.Errorf("warning: %q", got)
		}
	}
}

func TestHelpTable(t *testing.T) {
	t.Parallel()
	for name, options := range acceptedOptions {
		if commandHelp[name] == "" {
			t.Errorf("missing help for %s", name)
		}
		for option := range strings.FieldsSeq(options) {
			if optionHelp[option] == "" && optionHelp[name+" "+option] == "" {
				t.Errorf("missing help for %s --%s", name, option)
			}
		}
	}
}

func TestConfigOptionWarnings(t *testing.T) {
	t.Parallel()
	for arg, want := range map[string]string{
		"config:miscellanous:diff-extensions=-u -p":       "Ignoring unknown value 'miscellanous'; did you mean 'miscellany'?",
		"config:helpers:diff-cm=":                         "Ignoring unknown value 'diff-cm'; did you mean 'diff-cmd'?",
		"confi:auth:store-passwords=no":                   "Ignoring unknown value 'confi'; did you mean 'config'?\n" + diagnosticName() + ": warning: W205000: Unrecognized file in argument of --config-option",
		"config:auth:zzz=secret":                          "Ignoring unknown value 'zzz'",
		"config:auto-props:*.custom=svn:eol-style=native": "",
		"servers:groups:custom=example.org":               "",
		"config:helpers:diff-extensions=-u":               "",
	} {
		var out, stderr bytes.Buffer
		if want != "" {
			want = diagnosticName() + ": warning: W205000: " + want + "\n"
		}
		code := run(t.Context(), []string{"--version", "-q", "--config-option", arg}, nil, &out, &stderr)
		if code != 0 || out.String() != buildinfo.String()+"\n" || stderr.String() != want {
			t.Errorf("%s: %d %q %q", arg, code, out.String(), stderr.String())
		}
	}
}

func TestCommandHelp(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"help", "co"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	if got := stdout.String(); !strings.HasPrefix(got, "checkout (co): Check out a working copy") {
		t.Fatalf("output=%q", got)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), []string{"help", "unknown"}, strings.NewReader(""), &stdout, &stderr); code != 0 || stderr.String() != "\"unknown\": unknown command.\n\n" {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
}

func TestUnknownSubcommand(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"unknown"}, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Fatalf("code=%d", code)
	}
	if got := stderr.String(); !strings.Contains(got, "unknown subcommand") || !strings.HasPrefix(got, "gosvn: E") {
		t.Fatalf("stderr=%q", got)
	}
}

func TestParseRevisionRanges(t *testing.T) {
	t.Parallel()
	ranges, err := parseRevisionRanges("5:2,9")
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 2 || ranges[0].Start.Number != 5 || ranges[0].End.Number != 2 || ranges[1].Start.Number != 9 || ranges[1].End.Number != 9 {
		t.Fatalf("ranges=%#v", ranges)
	}
}

func TestWriteXMLEscapesValues(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	value := "<value>"
	if err := writeXML(&output, propertiesXML{Targets: []propertiesXMLTarget{{Path: "a&b", Properties: []propertyXML{{Name: "x", Value: &value}}}}}); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); !strings.Contains(got, `path="a&amp;b"`) || !strings.Contains(got, "&lt;value&gt;") {
		t.Fatalf("xml=%q", got)
	}
}

func TestListXMLLayout(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	list := listXMLList{Path: "a&b", Entries: []listXMLEntry{{Kind: "file", Name: "a><b"}}}
	if err := writeXML(&out, listXML{Lists: []listXMLList{list}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "<list\n   path=\"a&amp;b\">\n<entry\n   kind=\"file\">\n<name>a&gt;&lt;b</name>\n<commit\n") {
		t.Error(out.String())
	}
}

// The expected text is the output of svn 1.15.0.
func TestXMLLayout(t *testing.T) {
	t.Parallel()
	value, empty := "l1\n<l2>&\"\r", ""
	for _, tc := range []struct {
		value any
		want  string
	}{
		{propertiesXML{}, "<properties>\n</properties>\n"},
		{propertiesXML{Targets: []propertiesXMLTarget{{Path: "a\"&'b", Properties: []propertyXML{{Name: "p", Value: &value}, {Name: "q", Value: &empty}}}}}, "<properties>\n<target\n   path=\"a&quot;&amp;&apos;b\">\n<property\n   name=\"p\">l1\n&lt;l2&gt;&amp;\"&#13;</property>\n<property\n   name=\"q\"></property>\n</target>\n</properties>\n"},
		{[]logXMLEntry{{Revision: 1, Message: &empty}, {Revision: 2}}, "<logentry\n   revision=\"1\">\n<msg></msg>\n</logentry>\n<logentry\n   revision=\"2\">\n</logentry>\n"},
	} {
		var out bytes.Buffer
		if err := writeXMLElements(&out, tc.value); err != nil {
			t.Fatal(err)
		}
		if out.String() != tc.want {
			t.Errorf("got %q\nwant %q", out.String(), tc.want)
		}
	}
}

func TestParseGlobalOptions(t *testing.T) {
	t.Parallel()
	options, args, err := parseGlobalOptions([]string{"status", "--username", "alice", "--config-option=config:miscellany:global-ignores=*.tmp", "--non-interactive", "."})
	if err != nil {
		t.Fatal(err)
	}
	if options.username != "alice" || !options.nonInteractive || len(options.configOptions) != 1 {
		t.Fatalf("options=%#v", options)
	}
	if got := strings.Join(args, " "); got != "status ." {
		t.Fatalf("args=%q", got)
	}
}

func TestAuthListing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cb, err := makeCallbacks(globalOptions{configDir: dir, forceInteractive: true}, strings.NewReader("alice\nprivate\nyes\n"), io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	b, err := cb.Auth.ForSession(cb.Config, "host")
	if err != nil {
		t.Fatal(err)
	}
	c, err := b.GetCredentials(t.Context(), auth.Simple, "realm", "")
	if err != nil {
		t.Fatal(err)
	}
	b.Accepted(t.Context(), c)
	cb, err = makeCallbacks(globalOptions{configDir: dir, nonInteractive: true, noAuthCache: true}, nil, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	b, err = cb.Auth.ForSession(cb.Config, "host")
	if err != nil {
		t.Fatal(err)
	}
	c, err = b.GetCredentials(t.Context(), auth.Simple, "realm", "")
	if err != nil || c.Username != "alice" || c.Password != "private" || !b.NoAuthCache {
		t.Fatalf("expected --no-auth-cache to allow cache reads only: %v", err)
	}
	got := runCLI(t, "auth", "--config-dir", dir)
	if !strings.Contains(got, "Username: alice") || !strings.Contains(got, "Password: [not shown]") || strings.Contains(got, "private") {
		t.Fatal("bad auth listing")
	}
	if got := runCLI(t, "auth", "--config-dir", dir, "--show-passwords", "a[i-l]?ce", "r*m"); !strings.Contains(got, "Password: private") {
		t.Error("missing password")
	}
	for _, pattern := range [][]string{nil, {"private"}, {"alice", "nomatch"}} {
		var err bytes.Buffer
		if run(t.Context(), append([]string{"auth", "--config-dir", dir, "--remove"}, pattern...), strings.NewReader(""), io.Discard, &err) == 0 {
			t.Fatal("unsafe removal", pattern)
		}
	}
	if got := runCLI(t, "auth", "--config-dir", dir, "--remove", "a?i*", "r[e]alm"); got != "Deleted 1 matching credential from '"+dir+"'\n" {
		t.Error(got)
	}
	if got := runCLI(t, "auth", "--config-dir", dir); !strings.Contains(got, "is empty") {
		t.Error(got)
	}
}

func TestCredentialDefaults(t *testing.T) {
	t.Parallel()
	cb, err := makeCallbacks(globalOptions{configDir: t.TempDir(), username: "alice", password: "secret", nonInteractive: true}, nil, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	b, err := cb.Auth.ForSession(cb.Config, "example.org")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.GetCredentials(t.Context(), auth.SSLServerTrust, "realm", ""); !errors.Is(err, svn.ErrAuthnNoProvider) {
		t.Fatal(err)
	}
	c, err := b.GetCredentials(t.Context(), auth.Simple, "realm", "")
	if err != nil || !c.MaySave || c.Username != "alice" {
		t.Fatal("missing defaults")
	}
	b.Accepted(t.Context(), c)
	b.DefaultPassword = nil
	if _, err := b.GetCredentials(t.Context(), auth.Simple, "realm", ""); !errors.Is(err, svn.ErrAuthnNoProvider) {
		t.Fatal("noninteractive ask stored a password")
	}
}

func TestParseTrustFailures(t *testing.T) {
	t.Parallel()
	failures, err := parseTrustFailures("unknown-ca,cn-mismatch")
	if err != nil {
		t.Fatal(err)
	}
	if failures != auth.SSLTrustUnknownCA|auth.SSLTrustCNMismatch {
		t.Fatalf("failures = %d", failures)
	}
	if _, err := parseTrustFailures("unknown-ca,everything"); err == nil {
		t.Fatal("expected unknown failure to be rejected")
	}
}

func TestParseAcceptAndRevnum(t *testing.T) {
	t.Parallel()
	if choice, err := parseAccept("theirs-conflict"); err != nil || choice != 6 {
		t.Fatalf("choice=%v error=%v", choice, err)
	}
	if revision, err := parseRevnum("42"); err != nil || revision != 42 {
		t.Fatalf("revision=%v error=%v", revision, err)
	}
	if _, err := parseRevnum("BASE"); err == nil {
		t.Fatal("expected BASE to be rejected")
	}
}

func TestParseChangeRanges(t *testing.T) {
	t.Parallel()
	ranges, err := parseChangeRanges([]string{"5,-7", "9"})
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]svn.Revnum{{4, 5}, {7, 6}, {8, 9}}
	if len(ranges) != len(want) {
		t.Fatalf("ranges = %#v", ranges)
	}
	for index, revisionRange := range ranges {
		if revisionRange.Start.Number != want[index][0] || revisionRange.End.Number != want[index][1] {
			t.Fatalf("range %d = %#v, want %v", index, revisionRange, want[index])
		}
	}
	if _, err := parseChangeRanges([]string{"0"}); err == nil {
		t.Fatal("expected revision zero to be rejected")
	}
}

func TestCLIReadAndWorkingCopyMatrix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	if _, err := instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionPut, Path: "trunk/readme.txt", Content: []byte("hello\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/readme.txt", PropertyName: "custom:name", PropertyValue: []byte("value")},
	}, client.MuccOptions{RevisionProperties: svn.Props{props.Log: []byte("seed")}}); err != nil {
		t.Fatal(err)
	}

	var catOut, catErr bytes.Buffer
	if code := run(ctx, []string{"cat", rootURL + "/trunk", rootURL + "/trunk/readme.txt", rootURL + "/missing"}, strings.NewReader(""), &catOut, &catErr); code != 1 || catOut.String() != "hello\n" || !strings.Contains(catErr.String(), "W195007") || !strings.Contains(catErr.String(), "W160013") || !strings.Contains(catErr.String(), "E200009") {
		t.Fatalf("cat: %d %q %q", code, catOut.String(), catErr.String())
	}
	infoOutput := runCLI(t, "info", "--xml", rootURL+"/trunk/readme.txt")
	var info infoXML
	if err := xml.Unmarshal([]byte(infoOutput), &info); err != nil || len(info.Entries) != 1 || info.Entries[0].Kind != "file" {
		t.Fatalf("info XML=%q parsed=%#v error=%v", infoOutput, info, err)
	}
	if got := runCLI(t, "cat", rootURL+"/trunk/readme.txt"); got != "hello\n" {
		t.Fatalf("cat=%q", got)
	}
	if got := runCLI(t, "list", rootURL+"/trunk"); got != "readme.txt\n" {
		t.Fatalf("list=%q", got)
	}
	if got := runCLI(t, "list", "--search", "absent", "--search", "RÉADME.*", rootURL+"/trunk"); got != "readme.txt\n" {
		t.Fatalf("list --search=%q", got)
	}
	if got := runCLI(t, "list", "--search", "absent", rootURL+"/trunk"); got != "" {
		t.Fatalf("list --search=%q", got)
	}
	var listed listXML
	if output := runCLI(t, "list", "--xml", rootURL+"/trunk"); xml.Unmarshal([]byte(output), &listed) != nil || len(listed.Lists) != 1 || len(listed.Lists[0].Entries) != 1 || listed.Lists[0].Entries[0].Name != "readme.txt" {
		t.Fatalf("list XML=%q parsed=%#v", output, listed)
	}
	if got := runCLI(t, "propget", "custom:name", rootURL+"/trunk/readme.txt"); got != "value\n" {
		t.Fatalf("propget=%q", got)
	}
	if got := runCLI(t, "proplist", rootURL+"/trunk/readme.txt"); got != "Properties on '"+rootURL+"/trunk/readme.txt':\n  custom:name\n" {
		t.Fatalf("proplist=%q", got)
	}
	var propertyList propertiesXML
	if output := runCLI(t, "proplist", "--xml", rootURL+"/trunk/readme.txt"); xml.Unmarshal([]byte(output), &propertyList) != nil || len(propertyList.Targets) != 1 || len(propertyList.Targets[0].Properties) != 1 || strings.Contains(output, ">value<") {
		t.Fatalf("proplist XML=%q parsed=%#v", output, propertyList)
	}
	propertyList = propertiesXML{}
	if output := runCLI(t, "proplist", "--xml", "-v", rootURL+"/trunk/readme.txt"); xml.Unmarshal([]byte(output), &propertyList) != nil || propertyList.Targets[0].Properties[0].Value == nil || *propertyList.Targets[0].Properties[0].Value != "value" {
		t.Fatalf("verbose proplist XML=%q parsed=%#v", output, propertyList)
	}
	if got := runCLI(t, "log", rootURL+"/trunk/readme.txt"); !strings.Contains(got, "r1 |") || !strings.Contains(got, "seed") {
		t.Fatalf("log=%q", got)
	}
	if got := runCLI(t, "log", "-v", "--search", "SÉ?D", "--search-and", "RÉADME", rootURL+"/trunk"); !strings.Contains(got, "r1 |") {
		t.Fatalf("log search=%q", got)
	}
	if got := runCLI(t, "log", "--search", "SÉ?D", "--search-and", "RÉADME", rootURL+"/trunk"); got != "" {
		t.Fatalf("log search=%q", got)
	}
	var history logXML
	if output := runCLI(t, "log", "--xml", "-v", rootURL+"/trunk/readme.txt"); xml.Unmarshal([]byte(output), &history) != nil || len(history.Entries) != 1 || history.Entries[0].Paths == nil || history.Entries[0].Paths.Paths[0].CopyfromRev != nil {
		t.Fatalf("log XML=%q parsed=%#v", output, history)
	}
	if got := runCLI(t, "blame", rootURL+"/trunk/readme.txt"); !strings.Contains(got, "     1") || !strings.Contains(got, "hello") {
		t.Fatalf("blame=%q", got)
	}
	var attribution blameXML
	if output := runCLI(t, "blame", "--xml", rootURL+"/trunk/readme.txt"); xml.Unmarshal([]byte(output), &attribution) != nil || len(attribution.Targets) != 1 || len(attribution.Targets[0].Entries) != 1 || attribution.Targets[0].Entries[0].LineNumber != 1 {
		t.Fatalf("blame XML=%q parsed=%#v", output, attribution)
	}

	working := filepath.Join(t.TempDir(), "working")
	if got := runCLI(t, "checkout", rootURL+"/trunk", working); !strings.Contains(got, "Checked out revision 1.") {
		t.Fatalf("checkout=%q", got)
	}
	if err := os.WriteFile(filepath.Join(working, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", filepath.Join(working, "new.txt"))
	statusOutput := runCLI(t, "status", working)
	if !strings.Contains(statusOutput, "A       ") || !strings.Contains(statusOutput, "new.txt") {
		t.Fatalf("status=%q", statusOutput)
	}
	commitOutput := runCLI(t, "commit", "-m", "add new", working)
	if !strings.Contains(commitOutput, "Committed revision 2.") {
		t.Fatalf("commit=%q", commitOutput)
	}
	if got := runCLI(t, "status", "--xml", working); !strings.Contains(got, `<status>`) || !strings.Contains(got, "<target\n   path=\""+working+`">`) {
		t.Fatalf("status XML=%q", got)
	}
	if got := runCLI(t, "diff", "--summarize", "-r", "1:2", rootURL+"/trunk"); !strings.Contains(got, "A       ") || !strings.Contains(got, "new.txt") {
		t.Fatalf("diff summarize=%q", got)
	}
	var summary diffSummaryXML
	if output := runCLI(t, "diff", "--summarize", "--xml", "-r", "1:2", rootURL+"/trunk"); xml.Unmarshal([]byte(output), &summary) != nil || len(summary.Paths) != 1 || summary.Paths[0].Item != "added" || !strings.HasSuffix(summary.Paths[0].Path, "/trunk/new.txt") {
		t.Fatalf("diff XML=%q parsed=%#v", output, summary)
	}
}

func TestCLIMergedLog(t *testing.T) {
	t.Parallel()
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dump, err := os.Open("../../testdata/repos/mergeinfo.dump")
	if err != nil {
		t.Fatal(err)
	}
	defer dump.Close()
	if err := repo.Load(t.Context(), dump, repos.LoadOptions{}); err != nil {
		t.Fatal(err)
	}
	branch := repo.URL() + "/branches/feature"
	if got := runCLI(t, "log", "-g", "-l1", branch); !strings.Contains(got, "Merged via: r4") || strings.Count(got, " | 1 line") != 2 {
		t.Fatal(got)
	}
	var result logXML
	if got := runCLI(t, "log", "-g", "-l1", "--xml", branch); xml.Unmarshal([]byte(got), &result) != nil || len(result.Entries) != 1 || len(result.Entries[0].Children) != 1 || result.Entries[0].Children[0].Revision != 2 {
		t.Fatal(got)
	}
}

func seedUpdateAddCopyRepo(t *testing.T) string {
	t.Helper()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := repo.URL()
	_, err = client.New(nil).Mucc(ctx, url, []client.Action{
		{Kind: client.ActionMkdir, Path: "src"},
		{Kind: client.ActionMkdir, Path: "dst"},
		{Kind: client.ActionPut, Path: "gone", Content: []byte("old\n")},
		{Kind: client.ActionPut, Path: "src/a", Content: []byte("a\n")},
		{Kind: client.ActionPut, Path: "src/b", Content: []byte("b\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{props.Log: []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.New(nil).Mucc(ctx, url, []client.Action{
		{Kind: client.ActionDelete, Path: "gone", Revision: 1},
		{Kind: client.ActionPut, Path: "src/new", Content: []byte("new\n")},
		{Kind: client.ActionPut, Path: "src/a", Content: []byte("other\n")},
		{Kind: client.ActionSetProperty, Path: "src", PropertyName: "p", PropertyValue: []byte("v")},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{props.Log: []byte("edit")}})
	if err != nil {
		t.Fatal(err)
	}
	return url
}

func TestCLIUpdateAddCopy(t *testing.T) {
	seedURL := seedUpdateAddCopyRepo(t)
	mutatesRepo := map[string]bool{
		"importRules":  true,
		"shallowCopy":  true,
		"staleLock":    true,
		"switchCommit": true,
		"mixedCopy":    true,
		"nestedAdd":    true,
		"replaceTree":  true,
		"mixed":        true,
		"snapshot":     true,
		"history":      true,
	}
	writeFile := func(t *testing.T, p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []string{"safeCrop", "targetDelete", "logPeg", "logPaths", "relativeProps", "summaryWC", "recheckout", "pegCheckout", "mkdirPeg", "propChecks", "legacyExternal", "forceUpdate", "summary", "logEnd", "inherit", "ignoredTarget", "subdir", "sticky", "staleLock", "partial", "mixedCopy", "infoWC", "exclude", "nestedAdd", "obstruct", "missing", "noop", "restore", "ignore", "columns", "replace", "force", "peg", "multi", "snapshot", "history", "mixed", "move", "external", "replaceTree", "shadow", "bothDelete", "switchCommit", "shallowCopy", "copyDelete", "propPeg", "reverseElide", "nestedWarning", "externalSummary", "importRules", "exportVersioned", "logValidation", "commitLock"} {
		t.Run(test, func(t *testing.T) {
			if test != "relativeProps" && test != "subdir" {
				t.Parallel()
			}
			ctx := t.Context()
			url := seedURL
			if mutatesRepo[test] {
				url = seedUpdateAddCopyRepo(t)
			}
			write := func(p, s string) { writeFile(t, p, s) }
			w := filepath.Join(t.TempDir(), "wc")
			runCLI(t, "co", "-r1", url, w)
			src := filepath.Join(w, "src")
			a, b := filepath.Join(src, "a"), filepath.Join(src, "b")
			switch test {
			case "exportVersioned":
				out := filepath.Join(t.TempDir(), "export")
				write(filepath.Join(src, "private"), "secret")
				if got := runCLI(t, "export", src, out); !strings.Contains(got, "A    "+filepath.Join(out, "a")) {
					t.Error(got)
				}
				if _, err := os.Stat(filepath.Join(out, "private")); !os.IsNotExist(err) {
					t.Fatal("unversioned file exported")
				}
				runCLI(t, "export", "-r2", url+"/src/new@2", out)
				if _, err := os.Stat(filepath.Join(out, "new")); err != nil {
					t.Fatal(err)
				}
			case "logValidation":
				for input, code := range map[string]string{"a\x00b": "E205008", "a\nb\r\n": "E135000"} {
					name := filepath.Join(t.TempDir(), "message")
					write(name, input)
					var stdout, stderr bytes.Buffer
					if run(ctx, []string{"ci", "-F", name, a}, strings.NewReader(""), &stdout, &stderr) == 0 || !strings.Contains(stderr.String(), code) {
						t.Errorf("log error: %s", stderr.String())
					}
				}
			case "commitLock":
				db, err := wc.Open(ctx, w, wc.Options{Writable: true})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = db.Close() }()
				lock, err := db.AcquireLock(ctx, src, -1)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = lock.Release(ctx) }()
				if _, err := client.New(nil).Commit(ctx, w, wc.CommitOptions{Depth: svn.DepthInfinity}); !errors.Is(err, svn.ErrWCLocked) {
					t.Fatalf("locked commit: %v", err)
				}
			case "copyDelete":
				dst := filepath.Join(w, "branch")
				runCLI(t, "cp", src, dst)
				file := filepath.Join(dst, "a")
				runCLI(t, "rm", file)
				if got := runCLI(t, "st", dst); !strings.Contains(got, "D  +    "+file) {
					t.Fatal(got)
				}
				runCLI(t, "diff", "-r1", w)
				runCLI(t, "revert", file)
				if data, err := os.ReadFile(file); err != nil || string(data) != "a\n" { //nolint:gosec // the test names the file
					t.Fatalf("%q %v", data, err)
				}
			case "propPeg":
				if got := runCLI(t, "pl", "-v", url+"/src@1"); strings.Contains(got, "p\n") {
					t.Fatal(got)
				}
				if got := runCLI(t, "pl", "-v", src+"@2"); !strings.Contains(got, "v") {
					t.Fatal(got)
				}
			case "reverseElide":
				runCLI(t, "up", "-r2", w)
				if got := runCLI(t, "merge", "-c", "-2", url, w); !strings.Contains(got, "--- Eliding mergeinfo") {
					t.Fatal(got)
				}
			case "nestedWarning":
				nested := filepath.Join(w, "one", "two")
				if err := os.MkdirAll(nested, 0o755); err != nil {
					t.Fatal(err)
				}
				var out, stderr bytes.Buffer
				if run(ctx, []string{"st", nested}, strings.NewReader(""), &out, &stderr) != 0 || !strings.Contains(stderr.String(), "W155010") || out.Len() != 0 {
					t.Fatalf("%q %q", out.String(), stderr.String())
				}
			case "externalSummary":
				runCLI(t, "ps", "svn:externals", "^/src ext", w)
				runCLI(t, "up", "-r1", w)
				if got := runCLI(t, "up", "-r1", w); !strings.Contains(got, "External at revision") {
					t.Fatal(got)
				}
			case "importRules":
				rules := filepath.Join(w, "rules")
				runCLI(t, "mkdir", rules)
				runCLI(t, "ps", "svn:auto-props", "*.h = custom:lang=C;svn:eol-style=LF", rules)
				runCLI(t, "ci", "-m", "rules", rules)
				dir := t.TempDir()
				write(filepath.Join(dir, "a.h"), "one\r\ntwo\n")
				write(filepath.Join(dir, "a.o"), "ignored")
				runCLI(t, "import", "-m", "files", dir, url+"/rules/headers")
				headers := filepath.Join(t.TempDir(), "headers")
				runCLI(t, "co", url+"/rules/headers", headers)
				if got := runCLI(t, "pl", "-v", filepath.Join(headers, "a.h")); strings.Contains(got, "svn:mime-type") || !strings.Contains(got, "custom:lang") {
					t.Fatal(got)
				}
				if data, err := os.ReadFile(filepath.Join(headers, "a.h")); err != nil || string(data) != "one\ntwo\n" { //nolint:gosec // the test names the file
					t.Fatalf("%q %v", data, err)
				}
				if _, err := os.Stat(filepath.Join(headers, "a.o")); !os.IsNotExist(err) {
					t.Fatal(err)
				}
				h := filepath.Join(headers, "b.h")
				write(h, "text")
				runCLI(t, "add", h)
				if got := runCLI(t, "pg", "custom:lang", h); strings.TrimSpace(got) != "C" {
					t.Fatal(got)
				}
			case "shallowCopy":
				branch := filepath.Join(w, "branch")
				runCLI(t, "cp", url+"/src@1", branch)
				file := filepath.Join(branch, "a")
				write(file, "local edit")
				if got := runCLI(t, "ci", "--depth", "immediates", "-m", "shallow", w); !strings.Contains(got, "copies are always performed recursively") {
					t.Fatal(got)
				}
				if got := runCLI(t, "st", file); got != "M       "+file+"\n" {
					t.Fatal(got)
				}
				if got := runCLI(t, "cat", url+"/branch/a"); got != "a\n" {
					t.Fatal(got)
				}
			case "safeCrop":
				write(a, "edit")
				if _, err := client.New(nil).Checkout(ctx, url, w, 1, wc.UpdateOptions{Depth: svn.DepthEmpty, Force: true}); !errors.Is(err, svn.ErrClientModified) {
					t.Fatalf("forced crop: %v", err)
				}
				write(a, "a\n")
				write(a+".local", "unversioned")
				if _, err := client.New(nil).Checkout(ctx, url, w, 1, wc.UpdateOptions{Depth: svn.DepthEmpty}); !errors.Is(err, svn.ErrClientModified) {
					t.Fatalf("unversioned crop: %v", err)
				}
				if data, _ := os.ReadFile(a + ".local"); string(data) != "unversioned" { //nolint:gosec // the test names the file
					t.Fatal("lost unversioned child")
				}
			case "targetDelete":
				runCLI(t, "up", "-r0", a)
				if got := runCLI(t, "up", "-r1", src); !strings.Contains(got, "A    "+a) {
					t.Fatal(got)
				}
			case "logPeg":
				runCLI(t, "up", "-r2", w)
				if got := runCLI(t, "log", a+"@1"); strings.Contains(got, "r2 |") {
					t.Fatal(got)
				}
			case "logPaths":
				if got := runCLI(t, "log", url, "src/b", "dst"); strings.Contains(got, "r2 |") || strings.Count(got, "r1 |") != 1 {
					t.Fatal(got)
				}
			case "relativeProps":
				t.Chdir(w)
				runCLI(t, "ps", "custom", "value", "src")
				if got := runCLI(t, "pl", "--xml", "--show-inherited-props", "src/a"); !strings.Contains(got, src) {
					t.Fatal(got)
				}
			case "summaryWC":
				runCLI(t, "ps", "custom", "value", src)
				if got := runCLI(t, "di", "--summarize", "--ignore-properties", src); got != "" {
					t.Fatal(got)
				}
			case "recheckout":
				write(b, "local")
				runCLI(t, "co", url, w)
				if data, _ := os.ReadFile(b); string(data) != "local" { //nolint:gosec // the test names the file
					t.Fatal(string(data))
				}
			case "pegCheckout":
				runCLI(t, "co", url+"/src@1", filepath.Join(t.TempDir(), "wc"))
			case "mkdirPeg":
				runCLI(t, "mkdir", a+"2@")
				if _, err := os.Stat(a + "2"); err != nil {
					t.Fatal(err)
				}
			case "propChecks":
				c := client.New(nil)
				write(a, "a\nb\r\n")
				if err := c.SetProperty(ctx, a, props.EOLStyle, []byte("LF"), false); !errors.Is(err, svn.ErrIllegalTarget) {
					t.Errorf("mixed: %v", err)
				}
				runCLI(t, "ps", "svn:mime-type", "image/png", b)
				if err := c.SetProperty(ctx, b, props.EOLStyle, []byte("LF"), false); !errors.Is(err, svn.ErrIllegalTarget) {
					t.Errorf("binary: %v", err)
				}
				runCLI(t, "ps", "--force", "svn:executable", "yes", b)
				if got := runCLI(t, "pg", "svn:executable", b); got != "*\n" {
					t.Fatal(got)
				}
			case "legacyExternal":
				runCLI(t, "ps", "svn:externals", "vendor -r 1 "+url+"/dst\n^/src \"other dir\"", src)
				if got := runCLI(t, "pg", "--strict", "svn:externals", src); !strings.HasSuffix(got, "\n") {
					t.Fatal(got)
				}
			case "forceUpdate":
				write(filepath.Join(src, "new"), "local")
				if got := runCLI(t, "up", "--force", src); !strings.Contains(got, "E    "+filepath.Join(src, "new")) {
					t.Fatal(got)
				}
			case "summary":
				if got := runCLI(t, "di", "--summarize", "-r1:2", url+"/src"); !strings.Contains(got, " M      "+url+"/src\n") {
					t.Fatal(got)
				}
			case "logEnd":
				if got := runCLI(t, "log", "-l1", url); !strings.HasSuffix(got, strings.Repeat("-", 72)+"\n") {
					t.Fatal(got)
				}
			case "inherit":
				runCLI(t, "ps", "custom", "value", src)
				if got := runCLI(t, "pl", "--show-inherited-props", "-v", a); !strings.Contains(got, "from '"+src+"'") {
					t.Fatal(got)
				}
			case "ignoredTarget":
				write(a+".o", "object")
				if got := runCLI(t, "st", a+".o"); !strings.HasPrefix(got, "I       ") {
					t.Fatal(got)
				}
			case "subdir":
				t.Chdir(src)
				runCLI(t, "up", "-r2")
				if got := runCLI(t, "info", "--show-item", "revision", "a"); got != "2\n" {
					t.Fatal(got)
				}
			case "sticky":
				runCLI(t, "up", "-r1", "--set-depth", "immediates", src)
				if got := runCLI(t, "info", "--show-item", "depth", src); got != "immediates\n" {
					t.Fatal(got)
				}
				if got := runCLI(t, "info", "--show-item", "depth", w); got != "infinity\n" {
					t.Fatal(got)
				}
			case "staleLock":
				runCLI(t, "lock", b)
				runCLI(t, "unlock", "--force", url+"/src/b")
				runCLI(t, "up", w)
				if got := runCLI(t, "info", b); strings.Contains(got, "Lock Token:") {
					t.Fatal(got)
				}
			case "switchCommit":
				dst := filepath.Join(w, "dst")
				runCLI(t, "switch", "--ignore-ancestry", url+"/src", dst)
				write(filepath.Join(dst, "a"), "switched")
				runCLI(t, "ci", "-m", "switched", dst)
				if got := runCLI(t, "cat", url+"/src/a"); got != "switched" {
					t.Fatal(got)
				}
			case "partial":
				dst := filepath.Join(w, "partial")
				runCLI(t, "cp", src, dst)
				runCLI(t, "ps", "x", "change", filepath.Join(dst, "a"))
				if _, err := client.New(nil).Commit(ctx, filepath.Join(dst, "a"), wc.CommitOptions{Depth: svn.DepthInfinity}); err == nil || !strings.Contains(err.Error(), "not part of the commit") {
					t.Fatal(err)
				}
			case "mixedCopy":
				runCLI(t, "up", "-r2", a)
				dst := filepath.Join(w, "mixedCopy")
				runCLI(t, "cp", src, dst)
				if got := runCLI(t, "status", filepath.Join(dst, "a")); !strings.HasPrefix(got, "A  +") {
					t.Fatal(got)
				}
				runCLI(t, "ci", "-m", "mixed copy", dst)
				if got := runCLI(t, "cat", url+"/mixedCopy/a"); got != "other\n" {
					t.Fatal(got)
				}
			case "infoWC":
				runCLI(t, "cp", a, filepath.Join(w, "copy"))
				got := runCLI(t, "info", filepath.Join(w, "copy"))
				for _, s := range []string{"Working Copy Root Path: " + w, "Relative URL: ^/copy", "Copied From URL: " + url + "/src/a", "Checksum: "} {
					if !strings.Contains(got, s) {
						t.Fatal(got)
					}
				}
				if got := runCLI(t, "info", "--xml", a); !strings.Contains(got, "<schedule>normal</schedule>") {
					t.Fatal(got)
				}
				if got := runCLI(t, "info", "--show-item", "revision", a+"@1"); got != "1\n" {
					t.Fatal(got)
				}
			case "exclude":
				runCLI(t, "up", "--set-depth", "exclude", src)
				if _, err := os.Stat(a); !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if got := runCLI(t, "info", src); !strings.Contains(got, "Depth: exclude") {
					t.Fatal(got)
				}
				runCLI(t, "up", "-r1", w)
				if _, err := os.Stat(a); !os.IsNotExist(err) {
					t.Fatal(err)
				}
				runCLI(t, "up", "--set-depth", "infinity", "-r1", src)
				if _, err := os.Stat(a); err != nil {
					t.Fatal(err)
				}
			case "nestedAdd":
				dst := filepath.Join(w, "nested")
				runCLI(t, "cp", src, dst)
				runCLI(t, "cp", a, filepath.Join(dst, "third"))
				runCLI(t, "ci", "-m", "nested", w)
				if got := runCLI(t, "cat", url+"/nested/third"); got != "a\n" {
					t.Fatal(got)
				}
			case "obstruct", "missing":
				if test == "missing" {
					a = filepath.Join(w, "added")
					write(a, "new")
					runCLI(t, "add", a)
				}
				if err := os.Remove(a); err != nil {
					t.Fatal(err)
				}
				want := "scheduled for addition, but is missing"
				if test == "obstruct" {
					if err := os.Mkdir(a, 0o755); err != nil {
						t.Fatal(err)
					}
					want = "unexpectedly changed kind"
				}
				if _, err := client.New(nil).Commit(ctx, w, wc.CommitOptions{Depth: svn.DepthInfinity}); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatal(err)
				}
			case "shadow":
				runCLI(t, "mv", src, filepath.Join(w, "moved"))
				got := runCLI(t, "up", "-r2", w)
				if !strings.Contains(got, "   A "+filepath.Join(src, "new")) || !strings.Contains(got, "   U "+a) || !strings.Contains(got, "Tree conflicts: 1") {
					t.Fatal(got)
				}
				if xml := runCLI(t, "info", "--xml", src); !strings.Contains(xml, "<tree-conflict") || !strings.Contains(xml, `side="source-left"`) {
					t.Fatal(xml)
				}
				if _, err := os.Lstat(src); !os.IsNotExist(err) {
					t.Fatalf("recreated moved path %v", err)
				}
			case "bothDelete":
				gone := filepath.Join(w, "gone")
				runCLI(t, "rm", gone)
				got := runCLI(t, "up", "-r2", w)
				if !strings.Contains(got, "   C "+gone) {
					t.Fatal(got)
				}
				if got := runCLI(t, "info", "-R", w); !strings.Contains(got, "Path: "+gone+"\n") {
					t.Fatal(got)
				}
			case "replaceTree":
				runCLI(t, "up", "-r2", w)
				runCLI(t, "rm", src)
				if err := os.Mkdir(src, 0o755); err != nil {
					t.Fatal(err)
				}
				write(a, "replacement\n")
				runCLI(t, "add", src)
				got := runCLI(t, "st", src)
				if !strings.Contains(got, "A       "+a) || !strings.Contains(got, "D       "+b) {
					t.Fatal(got)
				}
				runCLI(t, "ci", "-m", "replace tree", src)
				if got := runCLI(t, "cat", url+"/src/a"); got != "replacement\n" {
					t.Fatal(got)
				}
			case "external":
				runCLI(t, "ps", "svn:externals", "^/src/b ext", src)
				if got := runCLI(t, "up", "-r1", w); strings.Count(got, "A    "+filepath.Join(src, "ext")) != 1 {
					t.Fatal(got)
				}
				if got := runCLI(t, "up", "-r1", filepath.Join(w, "dst")); strings.Contains(got, "Fetching external") {
					t.Fatal(got)
				}
				runCLI(t, "ps", "svn:externals", "^/src/b a", src)
				var stdout, stderr bytes.Buffer
				if run(ctx, []string{"--non-interactive", "up", "-r1", w}, strings.NewReader(""), &stdout, &stderr) == 0 {
					t.Fatal("external overwrote a versioned file")
				}
				if data, err := os.ReadFile(a); err != nil || string(data) != "a\n" { //nolint:gosec // the test names the file
					t.Fatalf("%q %v", data, err)
				}
			case "restore":
				if err := os.Remove(a); err != nil {
					t.Fatal(err)
				}
				if got := runCLI(t, "up", "-r1", a); !strings.Contains(got, "Restored '"+a+"'") {
					t.Fatal(got)
				}
				if data, err := os.ReadFile(a); err != nil || string(data) != "a\n" { //nolint:gosec // the test names the file
					t.Fatalf("restored %q %v", data, err)
				}
			case "ignore":
				dir := filepath.Join(w, "new")
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				write(filepath.Join(dir, "a.o"), "object")
				write(filepath.Join(dir, "a.c"), "source")
				runCLI(t, "ps", "svn:auto-props", "*.c = custom:lang=C", w)
				if got := runCLI(t, "add", dir); strings.Contains(got, "a.o") {
					t.Fatal(got)
				}
				if got := runCLI(t, "pg", "custom:lang", filepath.Join(dir, "a.c")); strings.TrimSpace(got) != "C" {
					t.Fatal(got)
				}
				if got := runCLI(t, "add", "--force", "--no-ignore", dir); !strings.Contains(got, "a.o") {
					t.Fatal(got)
				}
			case "move":
				runCLI(t, "changelist", "work", a)
				runCLI(t, "mv", a, b, filepath.Join(w, "dst"))
				moved := filepath.Join(w, "dst", "a")
				if got := runCLI(t, "info", "--show-item", "changelist", moved); got != "work\n" {
					t.Fatal(got)
				}
				got := runCLI(t, "st", w)
				if !strings.Contains(got, "moved from "+a) || !strings.Contains(got, "moved to "+filepath.Join(w, "dst", "b")) {
					t.Fatal(got)
				}
				if _, err := client.New(nil).Commit(ctx, moved, wc.CommitOptions{Depth: svn.DepthInfinity}); err == nil || !strings.Contains(err.Error(), "both sides") {
					t.Fatal(err)
				}
			case "mixed":
				runCLI(t, "up", "-r2", a)
				runCLI(t, "cp", "-m", "mixed", src, url+"/mixed")
				if got := runCLI(t, "cat", url+"/mixed/a"); got != "other\n" {
					t.Fatal(got)
				}
			case "noop":
				if got := runCLI(t, "up", "-r1", w); got != "Updating '"+w+"':\nAt revision 1.\n" {
					t.Fatal(got)
				}
			case "columns":
				write(a, "local\n")
				got := runCLI(t, "up", w)
				for _, s := range []string{"C    " + a, " U   " + src, "Text conflicts: 1"} {
					if !strings.Contains(got, s) {
						t.Fatal(got)
					}
				}
			case "replace":
				runCLI(t, "rm", a)
				write(a, "replacement")
				runCLI(t, "add", a)
				if got := runCLI(t, "st", "-v", w); !strings.Contains(got, "R                1") {
					t.Fatal(got)
				}
				if got := runCLI(t, "st", w); !strings.Contains(got, "R       "+a) {
					t.Fatal(got)
				}
			case "force":
				write(a+"2", "new")
				if got := runCLI(t, "add", "--force", w); got != "A         "+a+"2\n" {
					t.Fatal(got)
				}
			case "peg":
				write(a+"@", "new")
				runCLI(t, "add", a+"@@")
			case "multi":
				runCLI(t, "cp", a, b, filepath.Join(w, "dst"))
				for _, p := range []string{"a", "b"} {
					if _, err := os.Stat(filepath.Join(w, "dst", p)); err != nil {
						t.Fatal(err)
					}
				}
			case "snapshot":
				write(a, "local")
				runCLI(t, "rm", b)
				write(b+"2", "added")
				runCLI(t, "add", b+"2")
				runCLI(t, "cp", "--parents", "-m", "snapshot", src, url+"/tags/t")
				if got := runCLI(t, "cat", url+"/tags/t/a"); got != "local" {
					t.Fatal(got)
				}
				if got := runCLI(t, "ls", url+"/tags/t"); got != "a\nb2\n" {
					t.Fatal(got)
				}
			case "history":
				runCLI(t, "cp", "-m", "historical", url+"/src/a@1", url+"/gone@1", url+"/dst")
				if got := runCLI(t, "cat", url+"/dst/gone"); got != "old\n" {
					t.Fatal(got)
				}
				if got := runCLI(t, "cat", url+"/dst/a"); got != "a\n" {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestCLIURLMutationMatrix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	if got := runCLI(t, "mkdir", "--parents", "-m", "mkdir", rootURL+"/trunk/source"); !strings.Contains(got, "Committed revision 1.") {
		t.Fatalf("mkdir=%q", got)
	}
	if got := runCLI(t, "copy", "-m", "copy", rootURL+"/trunk/source", rootURL+"/trunk/copied"); !strings.Contains(got, "Committed revision 2.") {
		t.Fatalf("copy=%q", got)
	}
	if got := runCLI(t, "delete", "-m", "delete", rootURL+"/trunk/copied"); !strings.Contains(got, "Committed revision 3.") {
		t.Fatalf("delete=%q", got)
	}
}

func runCLI(t *testing.T, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), append([]string{"--non-interactive", "--no-auth-cache"}, args...), strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("gosvn %v: code=%d stderr=%q stdout=%q", args, code, stderr.String(), stdout.String())
	}
	return stdout.String()
}
