package repos

import (
	"fmt"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkLockUnlockMany(b *testing.B) {
	for _, count := range []int{1, 25} {
		b.Run(fmt.Sprintf("files=%d", count), func(b *testing.B) {
			ctx := b.Context()
			repo, err := Create(ctx, b.TempDir()+"/repo", CreateOptions{})
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = repo.Close() }()

			txn, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
			if err != nil {
				b.Fatal(err)
			}
			root, err := txn.Root(ctx)
			if err != nil {
				b.Fatal(err)
			}
			for _, dir := range []string{"/trunk", "/trunk/sub"} {
				if err = root.MakeDir(ctx, dir); err != nil {
					b.Fatal(err)
				}
			}
			revs := make(map[string]svn.Revnum, count)
			for i := range count {
				rel := fmt.Sprintf("trunk/sub/f-%03d.txt", i)
				if err = root.MakeFile(ctx, "/"+rel); err != nil {
					b.Fatal(err)
				}
				if err = root.ApplyText(ctx, "/"+rel, strings.NewReader("body\n")); err != nil {
					b.Fatal(err)
				}
				revs[rel] = 1
			}
			if _, err = repo.CommitTxn(ctx, txn, CommitOptions{}); err != nil {
				b.Fatal(err)
			}

			authed := repo.WithUser("alice")
			tokens := make(map[string]string, count)
			b.ReportAllocs()
			for b.Loop() {
				clear(tokens)
				if err := authed.LockMany(ctx, "/", revs, "alice", "batch", false, func(name string, lk *svn.Lock, cbErr error) error {
					if cbErr != nil {
						return cbErr
					}
					tokens[name] = lk.Token
					return nil
				}); err != nil {
					b.Fatal(err)
				}
				if err := authed.UnlockMany(ctx, "/", tokens, false, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
