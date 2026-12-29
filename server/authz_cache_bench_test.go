package server_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
)

func BenchmarkLoadInRepoAuthzFile(b *testing.B) {
	ctx := b.Context()
	repo, err := repos.Create(ctx, filepath.Join(b.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	txn, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		b.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/authz"); err != nil {
		b.Fatal(err)
	}
	authzBody := "[groups]\ndevs = alice, bob\n[/]\n* = r\n[/trunk]\n@devs = rw\n[/private]\n* =\nalice = rw\n"
	if err = root.ApplyText(ctx, "/authz", strings.NewReader(authzBody)); err != nil {
		b.Fatal(err)
	}
	info, err := repo.CommitTxn(ctx, txn, repos.CommitOptions{})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		rules, err := server.LoadAuthzFile(ctx, repo, info.Revision, "^/authz")
		if err != nil || rules == nil {
			b.Fatalf("LoadAuthzFile: (%v, %v)", rules, err)
		}
	}
}
