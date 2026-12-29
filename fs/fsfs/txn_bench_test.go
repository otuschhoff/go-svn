package fsfs

import (
	"bytes"
	"fmt"
	"testing"
)

func BenchmarkTxnBeginEditCommit(b *testing.B) {
	ctx := b.Context()
	created, err := Create(ctx, b.TempDir()+"/fs", CreateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	_ = created.Close()
	filesystem, err := OpenWithOptions(ctx, created.Path(), OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = filesystem.Close() }()

	sharedPayload := bytes.Repeat([]byte("shared representation line\n"), 200)
	tx0, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	r0, err := tx0.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = r0.MakeDir(ctx, "/trunk"); err != nil {
		b.Fatal(err)
	}
	if err = r0.MakeFile(ctx, "/trunk/seed.txt"); err != nil {
		b.Fatal(err)
	}
	if err = r0.ApplyText(ctx, "/trunk/seed.txt", bytes.NewReader(sharedPayload)); err != nil {
		b.Fatal(err)
	}
	rev, err := tx0.Commit(ctx, nil, false)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	var seq int
	for b.Loop() {
		seq++
		txn, err := filesystem.BeginTxn(ctx, rev)
		if err != nil {
			b.Fatal(err)
		}
		if err = txn.ChangeProperty(ctx, "svn:log", []byte("commit log\n")); err != nil {
			b.Fatal(err)
		}
		if err = txn.ChangeProperty(ctx, "svn:author", []byte("alice")); err != nil {
			b.Fatal(err)
		}
		root, err := txn.Root(ctx)
		if err != nil {
			b.Fatal(err)
		}
		p := fmt.Sprintf("/trunk/f-%d.txt", seq)
		if err = root.MakeFile(ctx, p); err != nil {
			b.Fatal(err)
		}
		if err = root.ChangeNodeProp(ctx, p, "custom:k", []byte("val")); err != nil {
			b.Fatal(err)
		}
		if err = root.ApplyText(ctx, p, bytes.NewReader(sharedPayload)); err != nil {
			b.Fatal(err)
		}
		rev, err = txn.Commit(ctx, nil, false)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTxnResumedHTTPv2Cycle(b *testing.B) {
	ctx := b.Context()
	filesystem, err := OpenWithOptions(ctx, func() string {
		f, cErr := Create(ctx, b.TempDir()+"/fs", CreateOptions{})
		if cErr != nil {
			b.Fatal(cErr)
		}
		_ = f.Close()
		return f.Path()
	}(), OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = filesystem.Close() }()

	payload := bytes.Repeat([]byte("httpv2 put body\n"), 64)
	rev, errRev := filesystem.YoungestRevision(ctx)
	if errRev != nil {
		b.Fatal(errRev)
	}

	b.ReportAllocs()
	var seq int
	for b.Loop() {
		seq++
		// Step 1: POST /!svn/me (BeginTxn + ChangeProperty)
		txn, err := filesystem.BeginTxn(ctx, rev)
		if err != nil {
			b.Fatal(err)
		}
		txnName := txn.Name()
		if err = txn.ChangeProperty(ctx, "svn:log", []byte("msg\n")); err != nil {
			b.Fatal(err)
		}
		// Step 2: PUT /!svn/txr/<txn>/f (OpenTxn + MakeFile + ApplyText)
		resumedPut, err := filesystem.OpenTxn(ctx, txnName)
		if err != nil {
			b.Fatal(err)
		}
		rPut, err := resumedPut.Root(ctx)
		if err != nil {
			b.Fatal(err)
		}
		p := fmt.Sprintf("/f-%d.txt", seq)
		if err = rPut.MakeFile(ctx, p); err != nil {
			b.Fatal(err)
		}
		if err = rPut.ApplyText(ctx, p, bytes.NewReader(payload)); err != nil {
			b.Fatal(err)
		}
		// Step 3: MERGE (OpenTxn + Commit)
		resumedMerge, err := filesystem.OpenTxn(ctx, txnName)
		if err != nil {
			b.Fatal(err)
		}
		rev, err = resumedMerge.Commit(ctx, nil, false)
		if err != nil {
			b.Fatal(err)
		}
	}
}
