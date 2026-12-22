package client_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

func TestCrossWorkingCopy(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	if _, err := c.Mucc(ctx, repo.URL(), []client.Action{{Kind: client.ActionMkdir, Path: "d"}, {Kind: client.ActionPut, Path: "d/f", Content: []byte("base")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}}); err != nil {
		t.Fatal(err)
	}
	src, dst := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "dst")
	if _, err := c.Checkout(ctx, repo.URL()+"/d", src, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Checkout(ctx, repo.URL(), dst, 1, wc.UpdateOptions{Depth: svn.DepthEmpty}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(src, "f")
	if err := os.WriteFile(file, []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Copy(ctx, src, filepath.Join(dst, "copy")); err != nil {
		t.Fatal(err)
	}
	if err := c.Move(ctx, file, filepath.Join(dst, "moved"), false); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"copy/f", "moved"} {
		info, err := c.WorkingInfo(ctx, filepath.Join(dst, p))
		if err != nil || !info.WorkingCopy.Copied || info.WorkingCopy.MovedFrom != "" {
			t.Fatalf("copy: %+v %v", info, err)
		}
	}
	if _, err := c.Commit(ctx, dst, wc.CommitOptions{Depth: svn.DepthInfinity, RevisionProperties: svn.Props{"svn:log": []byte("copies")}}); err != nil {
		t.Fatal(err)
	}
}

func TestCommitRepositoryRoot(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	commitRepositoryRoot(t, client.New(nil), repo.URL())
}

func commitRepositoryRoot(t *testing.T, c *client.Client, rootURL string) {
	t.Helper()
	ctx := t.Context()
	wcPath := filepath.Join(t.TempDir(), "wc")
	rev, err := c.Checkout(ctx, rootURL, wcPath, svn.InvalidRevnum, wc.UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(wcPath, "file")
	if err := os.WriteFile(file, []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Add(ctx, file, wc.AddOptions{}); err != nil {
		t.Fatal(err)
	}
	if info, err := c.Commit(ctx, wcPath, wc.CommitOptions{Depth: svn.DepthInfinity, RevisionProperties: svn.Props{"svn:log": []byte("root")}}); err != nil || info == nil || info.Revision != rev+1 {
		t.Fatalf("commit = %#v, %v", info, err)
	}
}

func TestCopyFromRepository(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	src := t.TempDir()
	if writeErr := os.WriteFile(filepath.Join(src, "file"), []byte("original"), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	log := svn.Props{props.Log: []byte("copy")}
	if _, importErr := c.Import(ctx, src, repo.URL(), "src", client.ImportOptions{Depth: svn.DepthInfinity, RevisionProperties: log}); importErr != nil {
		t.Fatal(importErr)
	}
	root := filepath.Join(t.TempDir(), "wc")
	if _, checkoutErr := c.Checkout(ctx, repo.URL(), root, 1, wc.UpdateOptions{Depth: svn.DepthEmpty}); checkoutErr != nil {
		t.Fatal(checkoutErr)
	}
	if copyURLToWCErr := c.CopyURLToWC(ctx, repo.URL()+"/src", filepath.Join(root, "parent", "copy"), svn.Revision{}, true); copyURLToWCErr != nil {
		t.Fatal(copyURLToWCErr)
	}
	if copyErr := c.Copy(ctx, repo.URL()+"/src/file@1", root); copyErr != nil {
		t.Fatal(copyErr)
	}
	db, err := wc.Open(ctx, root, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"parent/copy/file", "file"} {
		file := filepath.Join(root, name)
		info, infoErr := db.Info(ctx, file)
		if infoErr != nil || !info.Copied || info.CopyFromPath != "src/file" || info.CopyFromRevision != 1 {
			t.Fatalf("%s: %+v %v", name, info, infoErr)
		}
		if contents, err := os.ReadFile(file); err != nil || string(contents) != "original" {
			t.Fatalf("%s: %q %v", name, contents, err)
		}
	}
	child := filepath.Join(root, "parent", "copy", "file")
	if statusErr := db.Status(ctx, child, wc.StatusOptions{Verbose: true}, func(s *wc.Status) error {
		if !s.Copied || s.NodeStatus != wc.StatusNormal {
			t.Errorf("copied child = %+v", s)
		}
		return nil
	}); statusErr != nil {
		t.Fatal(statusErr)
	}
	testutil.Close(t, db)
	if writeErr := os.WriteFile(child, []byte("changed"), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, commitErr := c.Commit(ctx, root, wc.CommitOptions{Depth: svn.DepthInfinity, RevisionProperties: log}); commitErr != nil {
		t.Fatal(commitErr)
	}
	var out bytes.Buffer
	if catErr := c.Cat(ctx, repo.URL()+"/parent/copy/file", &out, client.CatOptions{}); catErr != nil || out.String() != "changed" {
		t.Fatalf("committed %q: %v", out.String(), catErr)
	}
	if copyErr := c.Copy(ctx, repo.URL()+"/src/file@1", filepath.Join(root, "old")); copyErr != nil {
		t.Fatal(copyErr)
	}
	db, err = wc.Open(ctx, root, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	info, err := db.Info(ctx, filepath.Join(root, "old"))
	if err != nil || info.CopyFromRevision != 1 {
		t.Fatalf("peg: %+v %v", info, err)
	}
}

func TestCommitTargets(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	root := filepath.Join(t.TempDir(), "wc")
	if _, checkoutErr := c.Checkout(ctx, repo.URL(), root, svn.InvalidRevnum, wc.UpdateOptions{Depth: svn.DepthInfinity}); checkoutErr != nil {
		t.Fatal(checkoutErr)
	}
	a, b, other := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "other")
	for _, name := range []string{a, b, other} {
		if writeErr := os.WriteFile(name, nil, 0o644); writeErr != nil {
			t.Fatal(writeErr)
		}
		if addErr := c.Add(ctx, name, wc.AddOptions{}); addErr != nil {
			t.Fatal(addErr)
		}
	}
	opts := wc.CommitOptions{Depth: svn.DepthInfinity, RevisionProperties: svn.Props{props.Log: []byte("two targets")}}
	if _, commitErr := c.CommitTargets(ctx, []string{a, filepath.Join(root, "unknown")}, opts); commitErr == nil {
		t.Fatal("accepted an unversioned target")
	}
	opts.Notify = func(n notify.Notify) {
		if n.Action == notify.ActionCommitCompleted {
			if writeErr := os.WriteFile(a, []byte("later"), 0o644); writeErr != nil {
				t.Fatal(writeErr)
			}
		}
	}
	commit, err := c.CommitTargets(ctx, []string{b, a, b}, opts)
	if err != nil || commit.Revision != 1 {
		t.Fatalf("commit = %+v, %v", commit, err)
	}
	db, err := wc.Open(ctx, root, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	for name, want := range map[string]svn.Revnum{root: 0, a: 1, b: 1, other: svn.InvalidRevnum} {
		info, err := db.Info(ctx, name)
		if err != nil || info.Revision != want {
			t.Errorf("%s: want r%d, got %+v, %v", name, want, info, err)
		}
	}
	if contents, err := os.ReadFile(a); err != nil || string(contents) != "later" {
		t.Fatalf("edit during commit: %q, %v", contents, err)
	}
}

func TestCopyURLPinsExternals(t *testing.T) {
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	revprops := svn.Props{"svn:log": []byte("test")}
	if _, mkdirURLErr := instance.MkdirURL(ctx, rootURL, []string{"trunk/source/nested", "trunk/external"}, true, revprops); mkdirURLErr != nil {
		t.Fatal(mkdirURLErr)
	}
	if _, muccErr := instance.Mucc(ctx, rootURL, []client.Action{{
		Kind: client.ActionSetProperty, Path: "trunk/source", PropertyName: props.Externals, PropertyValue: []byte("^/trunk/external ext\n"),
	}, {
		Kind: client.ActionSetProperty, Path: "trunk/source/nested", PropertyName: props.Externals, PropertyValue: []byte("../../external nested-ext\n"),
	}}, client.MuccOptions{RevisionProperties: revprops, BaseRevision: 1}); muccErr != nil {
		t.Fatal(muccErr)
	}
	if _, copyURLWithOptionsErr := instance.CopyURLWithOptions(ctx, rootURL, rootURL+"/trunk/source", "trunk/copied", 2, svn.NodeDir, client.CopyURLOptions{
		RevisionProperties: revprops,
		PinExternals:       true,
	}); copyURLWithOptionsErr != nil {
		t.Fatal(copyURLWithOptionsErr)
	}
	properties, err := instance.PropList(ctx, rootURL+"/trunk/copied", client.PropertyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(properties[props.Externals]), "^/trunk/external@2 ext\n"; got != want {
		t.Fatalf("pinned externals = %q, want %q", got, want)
	}
	properties, err = instance.PropList(ctx, rootURL+"/trunk/copied/nested", client.PropertyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(properties[props.Externals]), "../../external@2 nested-ext\n"; got != want {
		t.Fatalf("nested pinned externals = %q, want %q", got, want)
	}
}

func TestRepositoryReadAndMutationSequence(t *testing.T) {
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	var notifications []notify.Notify
	instance := client.New(&ra.Callbacks{Notify: func(event notify.Notify) { notifications = append(notifications, event) }})
	revprops := func(message string) svn.Props {
		return svn.Props{"svn:author": []byte("alice"), "svn:log": []byte(message)}
	}

	info, err := instance.MkdirURL(ctx, rootURL, []string{"trunk/nested"}, true, revprops("mkdir"))
	if err != nil || info.Revision != 1 {
		t.Fatalf("mkdir info=%#v error=%v", info, err)
	}
	info, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionPut, Path: "trunk/readme.txt", Content: []byte("hello\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/readme.txt", PropertyName: "custom:name", PropertyValue: []byte("readme")},
	}, client.MuccOptions{RevisionProperties: revprops("put"), BaseRevision: svn.InvalidRevnum})
	if err != nil || info.Revision != 2 {
		t.Fatalf("put info=%#v error=%v", info, err)
	}

	var contents bytes.Buffer
	if catErr := instance.Cat(ctx, rootURL+"/trunk/readme.txt@2", &contents, client.CatOptions{InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}, IgnoreKeywords: true}); catErr != nil || contents.String() != "hello\n" {
		t.Fatalf("cat=%q error=%v", contents.String(), catErr)
	}
	properties, err := instance.PropList(ctx, rootURL+"/trunk/readme.txt", client.PropertyOptions{InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}})
	if err != nil || string(properties["custom:name"]) != "readme" {
		t.Fatalf("properties=%v error=%v", properties, err)
	}
	var listed []string
	if listErr := instance.List(ctx, rootURL+"/trunk", client.ListOptions{InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}, Depth: svn.DepthImmediates}, func(entry client.ListEntry) error {
		listed = append(listed, entry.Path)
		return nil
	}); listErr != nil || len(listed) != 2 {
		t.Fatalf("listed=%v error=%v", listed, listErr)
	}

	info, err = instance.CopyURL(ctx, rootURL, rootURL+"/trunk/readme.txt", "trunk/copied.txt", 2, svn.NodeFile, revprops("copy"))
	if err != nil || info.Revision != 3 {
		t.Fatalf("copy info=%#v error=%v", info, err)
	}
	info, err = instance.MoveURL(ctx, rootURL, rootURL+"/trunk/copied.txt", "trunk/moved.txt", 3, svn.NodeFile, revprops("move"))
	if err != nil || info.Revision != 4 {
		t.Fatalf("move info=%#v error=%v", info, err)
	}
	info, err = instance.DeleteURL(ctx, rootURL, []string{"trunk/readme.txt"}, 4, revprops("delete"))
	if err != nil || info.Revision != 5 {
		t.Fatalf("delete info=%#v error=%v", info, err)
	}

	var logs []*svn.LogEntry
	if logErr := instance.Log(ctx, rootURL+"/trunk", client.LogOptions{InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionHead}}, DiscoverChangedPaths: true, Search: []string{"move"}}, func(entry *svn.LogEntry) error {
		logs = append(logs, entry)
		return nil
	}); logErr != nil || len(logs) != 1 || logs[0].Revision != 4 {
		t.Fatalf("logs=%#v error=%v", logs, logErr)
	}
	var logDiff bytes.Buffer
	if logErr := instance.Log(ctx, rootURL+"/trunk", client.LogOptions{
		Ranges:     []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 2}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}},
		DiffOutput: &logDiff, DiffOptions: client.DiffOptions{Depth: svn.DepthInfinity},
	}, func(*svn.LogEntry) error { return nil }); logErr != nil || !bytes.Contains(logDiff.Bytes(), []byte("+hello\n")) {
		t.Fatalf("log diff=%q error=%v", logDiff.String(), logErr)
	}

	importSource := filepath.Join(t.TempDir(), "import")
	if mkdirAllErr := os.MkdirAll(filepath.Join(importSource, "nested"), 0o755); mkdirAllErr != nil {
		t.Fatal(mkdirAllErr)
	}
	if writeFileErr := os.WriteFile(filepath.Join(importSource, "nested", "script.sh"), []byte("echo imported\n"), 0o755); writeFileErr != nil {
		t.Fatal(writeFileErr)
	}
	if writeFileErr := os.WriteFile(filepath.Join(importSource, "ignored.tmp"), []byte("ignored"), 0o644); writeFileErr != nil {
		t.Fatal(writeFileErr)
	}
	info, err = instance.Import(ctx, importSource, rootURL, "imported", client.ImportOptions{
		RevisionProperties: revprops("import"), Depth: svn.DepthInfinity, Parents: true, GlobalIgnores: []string{"*.tmp"},
		AutoProps: map[string]svn.Props{"*.sh": {"custom:script": []byte("yes"), "svn:mime-type": []byte("text/plain")}},
	})
	if err != nil || info.Revision != 6 {
		t.Fatalf("import info=%#v error=%v", info, err)
	}
	exportDestination := filepath.Join(t.TempDir(), "export")
	if _, exportErr := instance.Export(ctx, rootURL+"/imported", exportDestination, client.ExportOptions{InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 6}}}); exportErr != nil {
		t.Fatal(exportErr)
	}
	if content, err := os.ReadFile(filepath.Join(exportDestination, "nested", "script.sh")); err != nil || string(content) != "echo imported\n" {
		t.Fatalf("exported content=%q error=%v", content, err)
	}
	if _, statErr := os.Stat(filepath.Join(exportDestination, "ignored.tmp")); !os.IsNotExist(statErr) {
		t.Fatalf("ignored export stat error=%v", statErr)
	}
	properties, err = instance.PropList(ctx, rootURL+"/imported/nested/script.sh", client.PropertyOptions{InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 6}}})
	if _, executable := properties["svn:executable"]; err != nil || string(properties["custom:script"]) != "yes" || runtime.GOOS != "windows" && !executable {
		t.Fatalf("imported properties=%v error=%v", properties, err)
	}

	lock, err := instance.Lock(ctx, rootURL+"/trunk/moved.txt", client.LockOptions{Comment: "client lock"})
	if err != nil || lock == nil || lock.Token == "" {
		t.Fatalf("lock=%#v error=%v", lock, err)
	}
	lockedInfo, err := instance.Info(ctx, rootURL+"/trunk/moved.txt", client.InfoOptions{})
	if err != nil || lockedInfo.Lock == nil || lockedInfo.Lock.Token != lock.Token {
		t.Fatalf("locked info=%#v error=%v", lockedInfo, err)
	}
	if unlockErr := instance.Unlock(ctx, rootURL+"/trunk/moved.txt", false); unlockErr != nil {
		t.Fatal(unlockErr)
	}

	info, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionPut, Path: "imported/nested/script.sh", Content: []byte("first\nsecond\n")}}, client.MuccOptions{RevisionProperties: revprops("rewrite"), BaseRevision: 6})
	if err != nil || info.Revision != 7 {
		t.Fatalf("rewrite info=%#v error=%v", info, err)
	}
	info, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionPut, Path: "imported/nested/script.sh", Content: []byte("first\nchanged\nthird\n")}}, client.MuccOptions{RevisionProperties: revprops("edit"), BaseRevision: 7})
	if err != nil || info.Revision != 8 {
		t.Fatalf("edit info=%#v error=%v", info, err)
	}
	var difference bytes.Buffer
	left := client.DiffTarget{Target: rootURL + "/imported/nested/script.sh", Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 7}}
	right := client.DiffTarget{Target: rootURL + "/imported/nested/script.sh", Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 8}}
	if diffErr := instance.Diff(ctx, left, right, &difference, client.DiffOptions{}); diffErr != nil || !bytes.Contains(difference.Bytes(), []byte("-second\n+changed\n+third\n")) {
		t.Fatalf("diff=%q error=%v", difference.String(), diffErr)
	}
	var summaries []client.DiffSummary
	if diffSummarizeErr := instance.DiffSummarize(ctx, left, right, client.DiffOptions{}, func(summary client.DiffSummary) error {
		summaries = append(summaries, summary)
		return nil
	}); diffSummarizeErr != nil || len(summaries) != 1 || summaries[0].NodeStatus != 'M' {
		t.Fatalf("summaries=%#v error=%v", summaries, diffSummarizeErr)
	}
	var blame []client.BlameLine
	if blameErr := instance.Blame(ctx, rootURL+"/imported/nested/script.sh", client.BlameOptions{
		InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 8}},
		Start:       svn.Revision{Kind: svn.RevisionNumber, Number: 6}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 8},
	}, func(line client.BlameLine) error {
		blame = append(blame, line)
		return nil
	}); blameErr != nil || len(blame) != 3 || blame[0].Revision != 7 || blame[1].Revision != 8 || blame[2].Revision != 8 {
		t.Fatalf("blame=%#v error=%v", blame, blameErr)
	}

	info, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk/moved.txt", PropertyName: "svn:needs-lock", PropertyValue: []byte("*")},
		{Kind: client.ActionPut, Path: "trunk/translated.txt", Content: []byte("$Rev$\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/translated.txt", PropertyName: "svn:keywords", PropertyValue: []byte("Rev")},
	}, client.MuccOptions{RevisionProperties: revprops("needs lock and translated file"), BaseRevision: 8})
	if err != nil || info.Revision != 9 {
		t.Fatalf("needs-lock info=%#v error=%v", info, err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, checkoutErr := instance.Checkout(ctx, rootURL, working, 9, wc.UpdateOptions{Depth: svn.DepthInfinity}); checkoutErr != nil {
		t.Fatal(checkoutErr)
	}
	translatedFile := filepath.Join(working, "trunk", "translated.txt")
	var cleanSummary []client.DiffSummary
	if diffSummarizeErr := instance.DiffSummarize(ctx,
		client.DiffTarget{Target: translatedFile, Revision: svn.Revision{Kind: svn.RevisionBase}},
		client.DiffTarget{Target: translatedFile, Revision: svn.Revision{Kind: svn.RevisionWorking}},
		client.DiffOptions{}, func(summary client.DiffSummary) error {
			cleanSummary = append(cleanSummary, summary)
			return nil
		}); diffSummarizeErr != nil || len(cleanSummary) != 0 {
		t.Fatalf("clean translated diff=%#v error=%v", cleanSummary, diffSummarizeErr)
	}
	workingScript := filepath.Join(working, "imported", "nested", "script.sh")
	if writeFileErr := os.WriteFile(workingScript, []byte("local modification\n"), 0o755); writeFileErr != nil {
		t.Fatal(writeFileErr)
	}
	contents.Reset()
	if catErr := instance.Cat(ctx, workingScript, &contents, client.CatOptions{IgnoreKeywords: true}); catErr != nil || contents.String() != "first\nchanged\nthird\n" {
		t.Fatalf("default WC cat=%q error=%v", contents.String(), catErr)
	}
	contents.Reset()
	if catErr := instance.Cat(ctx, workingScript, &contents, client.CatOptions{InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionWorking}}, IgnoreKeywords: true}); catErr != nil || contents.String() != "local modification\n" {
		t.Fatalf("working WC cat=%q error=%v", contents.String(), catErr)
	}
	workingFile := filepath.Join(working, "trunk", "moved.txt")
	lock, err = instance.Lock(ctx, workingFile, client.LockOptions{Comment: "working lock"})
	if err != nil || lock == nil {
		t.Fatalf("working lock=%#v error=%v", lock, err)
	}
	workingInfo, err := instance.Info(ctx, workingFile, client.InfoOptions{})
	if err != nil || workingInfo.WorkingCopy == nil || workingInfo.WorkingCopy.Lock == nil || workingInfo.WorkingCopy.Lock.Token != lock.Token {
		t.Fatalf("working lock info=%#v error=%v", workingInfo, err)
	}
	if mode, statErr := os.Stat(workingFile); statErr != nil || mode.Mode().Perm()&0o200 == 0 {
		t.Fatalf("locked file mode=%v error=%v", mode, statErr)
	}
	if unlockErr := instance.Unlock(ctx, workingFile, false); unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if mode, statErr := os.Stat(workingFile); statErr != nil || mode.Mode().Perm()&0o222 != 0 {
		t.Fatalf("unlocked file mode=%v error=%v", mode, statErr)
	}
	localhostRoot := strings.Replace(rootURL, "file://", "file://localhost", 1)
	if relocateErr := instance.Relocate(ctx, working, localhostRoot); relocateErr != nil {
		t.Fatal(relocateErr)
	}
	database, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	if database.RepositoryRoot() != localhostRoot {
		t.Fatalf("relocated root=%q, want %q", database.RepositoryRoot(), localhostRoot)
	}

	info, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionSetProperty, Path: "", PropertyName: "custom:root", PropertyValue: []byte("root value")}}, client.MuccOptions{RevisionProperties: revprops("root property"), BaseRevision: 9})
	if err != nil || info.Revision != 10 {
		t.Fatalf("root property info=%#v error=%v", info, err)
	}
	properties, err = instance.PropList(ctx, rootURL, client.PropertyOptions{InfoOptions: client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 10}}})
	if err != nil || string(properties["custom:root"]) != "root value" {
		t.Fatalf("root properties=%v error=%v", properties, err)
	}
	var rootSummary []client.DiffSummary
	if diffSummarizeErr := instance.DiffSummarize(ctx,
		client.DiffTarget{Target: rootURL, Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 9}},
		client.DiffTarget{Target: rootURL, Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 10}},
		client.DiffOptions{}, func(summary client.DiffSummary) error {
			rootSummary = append(rootSummary, summary)
			return nil
		}); diffSummarizeErr != nil || len(rootSummary) != 1 || rootSummary[0].Path != "." || !rootSummary[0].PropertiesChanged {
		t.Fatalf("root property diff=%#v error=%v", rootSummary, diffSummarizeErr)
	}
	info, err = instance.MkdirURL(ctx, rootURL, []string{"trunk/new/deep"}, true, revprops("parents"))
	if err != nil || info.Revision != 11 {
		t.Fatalf("parents info=%#v error=%v", info, err)
	}
	foundLocked, foundUnlocked, foundPostfix := false, false, false
	for _, event := range notifications {
		foundLocked = foundLocked || event.Action == notify.ActionLocked
		foundUnlocked = foundUnlocked || event.Action == notify.ActionUnlocked
		foundPostfix = foundPostfix || event.Action == notify.ActionCommitPostfixTxdelta
	}
	if !foundLocked || !foundUnlocked || !foundPostfix {
		t.Fatalf("notifications missing lock=%t unlock=%t commit=%t", foundLocked, foundUnlocked, foundPostfix)
	}
}

func TestImportMergesDirectoriesWithoutOverwritingFiles(t *testing.T) {
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	revprops := func(message string) svn.Props { return svn.Props{"svn:log": []byte(message)} }
	if _, mkdirURLErr := instance.MkdirURL(ctx, rootURL, []string{"existing"}, false, revprops("mkdir")); mkdirURLErr != nil {
		t.Fatal(mkdirURLErr)
	}
	source := t.TempDir()
	if writeFileErr := os.WriteFile(filepath.Join(source, "file"), []byte("original\n"), 0o644); writeFileErr != nil {
		t.Fatal(writeFileErr)
	}
	if info, importErr := instance.Import(ctx, source, rootURL, "existing", client.ImportOptions{RevisionProperties: revprops("import"), Depth: svn.DepthInfinity}); importErr != nil || info.Revision != 2 {
		t.Fatalf("import info=%#v error=%v", info, importErr)
	}
	if _, importErr := instance.Import(ctx, source, rootURL, "existing", client.ImportOptions{RevisionProperties: revprops("duplicate"), Depth: svn.DepthInfinity, Force: true}); importErr == nil {
		t.Fatal("forced import overwrote an existing repository file")
	}
	var contents bytes.Buffer
	if catErr := instance.Cat(ctx, rootURL+"/existing/file", &contents, client.CatOptions{IgnoreKeywords: true}); catErr != nil || contents.String() != "original\n" {
		t.Fatalf("repository content=%q error=%v", contents.String(), catErr)
	}
	single := filepath.Join(t.TempDir(), "script.sh")
	if writeFileErr := os.WriteFile(single, []byte("echo single\n"), 0o755); writeFileErr != nil {
		t.Fatal(writeFileErr)
	}
	ignored, err := instance.Import(ctx, single, rootURL, "existing/script.sh", client.ImportOptions{
		RevisionProperties: revprops("ignored"), Parents: true, GlobalIgnores: []string{"*.sh"},
	})
	if err != nil || ignored.Revision != svn.InvalidRevnum {
		t.Fatalf("ignored import info=%#v error=%v", ignored, err)
	}
	info, err := instance.Import(ctx, single, rootURL, "nested/script.sh", client.ImportOptions{
		RevisionProperties: revprops("single"), Parents: true,
		AutoProps: map[string]svn.Props{"*.sh": {"custom:script": []byte("yes"), "svn:mime-type": []byte("text/plain")}},
	})
	if err != nil || info.Revision != 3 {
		t.Fatalf("single import info=%#v error=%v", info, err)
	}
	properties, err := instance.PropList(ctx, rootURL+"/nested/script.sh", client.PropertyOptions{})
	if _, executable := properties["svn:executable"]; err != nil || string(properties["custom:script"]) != "yes" || runtime.GOOS != "windows" && !executable {
		t.Fatalf("single import properties=%v error=%v", properties, err)
	}
	info, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionDelete, Path: "nested/script.sh", Revision: 3},
		{Kind: client.ActionPut, Path: "nested/script.sh", Content: []byte("replacement\n")},
		{Kind: client.ActionSetProperty, Path: "nested/script.sh", PropertyName: "custom:replacement", PropertyValue: []byte("yes")},
	}, client.MuccOptions{RevisionProperties: revprops("replace"), BaseRevision: 3})
	if err != nil || info.Revision != 4 {
		t.Fatalf("replacement info=%#v error=%v", info, err)
	}
	contents.Reset()
	if err := instance.Cat(ctx, rootURL+"/nested/script.sh", &contents, client.CatOptions{IgnoreKeywords: true}); err != nil || contents.String() != "replacement\n" {
		t.Fatalf("replacement content=%q error=%v", contents.String(), err)
	}
}
