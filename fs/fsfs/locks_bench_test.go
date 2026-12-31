package fsfs

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/fsaccess"
)

func BenchmarkLockUnlockSingle(b *testing.B) {
	ctx := b.Context()
	filesystem, err := Create(ctx, b.TempDir()+"/fs", CreateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = filesystem.Close() }()

	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	for _, dir := range []string{"/trunk", "/trunk/pkg", "/trunk/pkg/sub"} {
		if err = root.MakeDir(ctx, dir); err != nil {
			b.Fatal(err)
		}
	}
	const target = "/trunk/pkg/sub/file.go"
	if err = root.MakeFile(ctx, target); err != nil {
		b.Fatal(err)
	}
	if err = root.ApplyText(ctx, target, strings.NewReader("package sub\n")); err != nil {
		b.Fatal(err)
	}
	rev, err := txn.Commit(ctx, nil, false)
	if err != nil {
		b.Fatal(err)
	}

	lockCtx := fsaccess.WithUser(fsaccess.WithLockTarget(ctx, fsaccess.LockTarget{Revision: rev}), "alice")
	b.ReportAllocs()
	var seq int
	for b.Loop() {
		seq++
		tok := fmt.Sprintf("opaquelocktoken:bench-%d", seq)
		if _, err := filesystem.Lock(lockCtx, target, tok, "alice", "bench", time.Time{}, false); err != nil {
			b.Fatal(err)
		}
		if err := filesystem.Unlock(lockCtx, target, tok, false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLockDigestLongPath(b *testing.B) {
	const longPath = "/trunk/services/authentication/internal/middleware/token_validator_conformity_test.go"
	b.Run("WithinStack256B", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if d := lockDigest(longPath); len(d) != 32 {
				b.Fatal(d)
			}
		}
	})
	over256 := "/" + strings.Repeat("segment-0123456789/", 20) + "leaf.txt"
	b.Run("OverStack256B", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if d := lockDigest(over256); len(d) != 32 {
				b.Fatal(d)
			}
		}
	})
}
