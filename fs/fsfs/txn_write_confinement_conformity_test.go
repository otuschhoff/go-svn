package fsfs

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestTxnWriteAndProtorevConfinementAndLegacyTxnFileLength(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Non-regular directory at db/txn-current fails BeginTxn with ErrFSCorrupt.
	dir := filepath.Join(t.TempDir(), "txn-current-dir")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	txnCurPath := filepath.Join(dir, "db", "txn-current")
	_ = os.Remove(txnCurPath)
	if err = os.MkdirAll(txnCurPath, 0o750); err != nil {
		t.Fatalf("MkdirAll(txn-current): %v", err)
	}
	if _, err = fsys.BeginTxn(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("BeginTxn(directory at db/txn-current) = %v, want ErrFSCorrupt", err)
	}

	verifyTxnRootLegacyZeroExpandedFileLength(t)
	if runtime.GOOS != "windows" {
		verifyTxnAndProtorevSymlinkConfinement(t)
	}
}

func verifyTxnRootLegacyZeroExpandedFileLength(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "txn-filelen")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	trIface, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = trIface.MakeFile(ctx, "/legacy-plain.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = trIface.MakeFile(ctx, "/empty-delta.txt"); err != nil {
		t.Fatalf("MakeFile(empty): %v", err)
	}
	tr := trIface.(*TxnRoot)
	sum := md5.Sum([]byte("twelve-bytes"))
	tr.node.children["legacy-plain.txt"].text = &Representation{
		Revision:     0,
		Item:         0,
		Length:       12,
		ExpandedSize: 0,
		MD5:          hex.EncodeToString(sum[:]),
	}
	tr.node.children["empty-delta.txt"].text = &Representation{
		Revision:     0,
		Item:         0,
		Length:       4,
		ExpandedSize: 0,
		MD5:          "d41d8cd98f00b204e9800998ecf8427e",
		SHA1:         emptySHA1Hex,
	}

	insp := trIface.(fsapi.TxnRootInspector)
	if n, fErr := insp.FileLength(ctx, "/legacy-plain.txt"); fErr != nil || n != 12 {
		t.Fatalf("TxnRoot.FileLength(legacy PLAIN ExpandedSize=0) = (%d, %v), want (12, nil)", n, fErr)
	}
	if n, fErr := insp.FileLength(ctx, "/empty-delta.txt"); fErr != nil || n != 0 {
		t.Fatalf("TxnRoot.FileLength(empty DELTA ExpandedSize=0) = (%d, %v), want (0, nil)", n, fErr)
	}
}

func verifyTxnAndProtorevSymlinkConfinement(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "txn-symlink")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outside): %v", err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if err = outsideRoot.WriteFile("secret", []byte("do-not-touch\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(secret): %v", err)
	}
	secretPath := filepath.Join(outsideDir, "secret")

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}

	txImpl := tx.(*Transaction)

	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// 1. Symlinked .txn/props is rejected by Properties() and ChangeProperty() without touching external target.
	propsRel := txImpl.txnFileRelative("props")
	propsPath := txImpl.path("props")
	origProps, err := dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(props): %v", err)
	}
	_ = dbRoot.Remove(propsRel)
	if err = os.Symlink(secretPath, propsPath); err != nil {
		t.Fatalf("Symlink(props): %v", err)
	}
	if _, err = tx.Properties(ctx); err == nil {
		t.Fatal("Properties() succeeded across escaping .txn/props symlink")
	}
	if err = tx.ChangeProperty(ctx, "svn:log", []byte("blocked")); err == nil {
		t.Fatal("ChangeProperty() succeeded across escaping .txn/props symlink")
	}
	_ = os.Remove(propsPath)
	if err = dbRoot.WriteFile(propsRel, origProps, 0o600); err != nil {
		t.Fatalf("restore props: %v", err)
	}

	// 2. Symlinked protorev is rejected by ApplyText() and Commit() without touching external target.
	protoPath := txImpl.protorevPath()
	_ = os.Remove(protoPath)
	if err = os.Symlink(secretPath, protoPath); err != nil {
		t.Fatalf("Symlink(protorev): %v", err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", strings.NewReader("payload\n")); err == nil {
		t.Fatal("ApplyText() succeeded across escaping protorev symlink")
	}
	if _, err = tx.Commit(ctx, nil, false); err == nil {
		t.Fatal("Commit() succeeded across escaping protorev symlink")
	}

	gotSecret, err := outsideRoot.ReadFile("secret")
	if err != nil || string(gotSecret) != "do-not-touch\n" {
		t.Fatalf("outside secret = %q (err=%v), want do-not-touch", gotSecret, err)
	}
}
