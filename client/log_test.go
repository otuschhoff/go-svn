package client_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestMergedLogMarkers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dump, err := os.Open("../testdata/repos/mergeinfo.dump")
	if err != nil {
		t.Fatal(err)
	}
	defer dump.Close()
	if err = repo.Load(ctx, dump, repos.LoadOptions{}); err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	branch := repo.URL() + "/branches/feature"
	var entries []*svn.LogEntry
	err = c.Log(ctx, branch, client.LogOptions{IncludeMerged: true, Limit: 1}, func(entry *svn.LogEntry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil || len(entries) != 3 || entries[0].Revision != 4 || !entries[0].HasChildren ||
		entries[1].Revision != 2 || entries[1].SubtractiveMerge || entries[2].Revision != svn.InvalidRevnum {
		t.Fatalf("expected r4, r2, end; got %v, %v", entries, err)
	}

	entries = nil
	err = c.Log(ctx, branch, client.LogOptions{IncludeMerged: true, Search: []string{"RÉCORD m?rgeinfo"}}, func(entry *svn.LogEntry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil || len(entries) != 2 || entries[0].Revision != 4 || entries[1].Revision != svn.InvalidRevnum {
		t.Fatalf("expected r4, end after search; got %v, %v", entries, err)
	}

	_, err = c.Mucc(ctx, repo.URL(), []client.Action{{
		Kind: client.ActionSetProperty, Path: "branches/feature", PropertyName: "svn:mergeinfo", PropertyValue: []byte("/trunk:2*"),
	}}, client.MuccOptions{BaseRevision: 4, RevisionProperties: svn.Props{"svn:log": []byte("partial")}})
	if err != nil {
		t.Fatal(err)
	}
	var partial bool
	err = c.MergeinfoLog(ctx, repo.URL()+"/trunk", branch, svn.Revision{Kind: svn.RevisionHead}, true, 2, 2, func(entry *svn.LogEntry) error {
		partial = entry.NonInheritable
		return nil
	})
	if err != nil || !partial {
		t.Fatalf("non-inheritable merge = %t, %v", partial, err)
	}
}
