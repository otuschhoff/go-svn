package fs_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	_ "github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
)

func ExampleOpen() {
	ctx := context.Background()
	directory, err := os.MkdirTemp("", "go-svn-example-")
	if err != nil {
		return
	}
	defer func() {
		if removeErr := os.RemoveAll(directory); removeErr != nil {
			fmt.Println(removeErr)
		}
	}()
	repository, err := repos.Create(ctx, filepath.Join(directory, "repository"), repos.CreateOptions{})
	if err != nil {
		return
	}
	closeHandle := func(c io.Closer) {
		if closeErr := c.Close(); closeErr != nil {
			fmt.Println(closeErr)
		}
	}
	defer closeHandle(repository)
	filesystem, err := fs.Open(ctx, repository.Path())
	if err != nil {
		return
	}
	if closer, ok := filesystem.(io.Closer); ok {
		defer closeHandle(closer)
	}
	revision, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return
	}
	fmt.Println(revision)
	// Output: 0
}

func Example_commitAndBatchLock() {
	ctx := context.Background()
	directory, err := os.MkdirTemp("", "go-svn-fs-txn-")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(directory) }()

	repository, err := repos.Create(ctx, filepath.Join(directory, "repo"), repos.CreateOptions{})
	if err != nil {
		return
	}
	defer func() { _ = repository.Close() }()

	filesystem, err := fs.Open(ctx, repository.Path())
	if err != nil {
		return
	}
	if closer, ok := filesystem.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}

	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		return
	}
	txnName := txn.Name()
	txnRoot, err := txn.Root(ctx)
	if err != nil {
		return
	}
	if err = txnRoot.MakeDir(ctx, "/trunk"); err != nil {
		return
	}
	if err = txnRoot.MakeFile(ctx, "/trunk/README.txt"); err != nil {
		return
	}
	if err = txnRoot.ApplyText(ctx, "/trunk/README.txt", bytes.NewReader([]byte("hello\n"))); err != nil {
		return
	}

	// Resume the persisted transaction via TxnOpener and publish r1.
	resumed, err := filesystem.(fs.TxnOpener).OpenTxn(ctx, txnName)
	if err != nil {
		return
	}
	rev, err := resumed.Commit(ctx, nil, false)
	if err != nil {
		return
	}

	batchLocker := filesystem.(fs.BatchLocker)
	targets := []fs.BatchLockTarget{{ //nolint:gosec // example WebDAV lock token URI
		Path:          "/trunk/README.txt",
		Token:         "urn:uuid:00000000-0000-4000-8000-000000000001",
		Revision:      rev,
		CheckRevision: true,
	}}
	locked, err := batchLocker.LockBatch(ctx, targets, "alice", "editing", time.Time{}, false)
	if err != nil || locked[0].Err != nil {
		return
	}
	unlockTargets := []fs.BatchUnlockTarget{{
		Path:  "/trunk/README.txt",
		Token: locked[0].Lock.Token,
	}}
	unlockErrs, err := batchLocker.UnlockBatch(ctx, unlockTargets, true)
	if err != nil || unlockErrs[0] != nil {
		return
	}
	fmt.Printf("committed r%d, locked=%v\n", rev, locked[0].Lock.Owner)
	// Output: committed r1, locked=alice
}

func ExampleRoot() {
	ctx := context.Background()
	directory, err := os.MkdirTemp("", "go-svn-fs-root-")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(directory) }()

	repository, err := repos.Create(ctx, filepath.Join(directory, "repo"), repos.CreateOptions{})
	if err != nil {
		return
	}
	defer func() { _ = repository.Close() }()

	filesystem, err := fs.Open(ctx, repository.Path())
	if err != nil {
		return
	}
	if closer, ok := filesystem.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}

	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		return
	}
	if err = txn.ChangeProperty(ctx, "svn:log", []byte("initial")); err != nil {
		return
	}
	txnRoot, err := txn.Root(ctx)
	if err != nil {
		return
	}
	if err = txnRoot.MakeFile(ctx, "/hello.txt"); err != nil {
		return
	}
	if err = txnRoot.ApplyText(ctx, "/hello.txt", bytes.NewReader([]byte("v1\n"))); err != nil {
		return
	}
	rev, err := txn.Commit(ctx, nil, false)
	if err != nil {
		return
	}

	// Compare-and-swap revision property update (dontCare = false).
	if err = filesystem.ChangeRevisionProp(ctx, rev, "svn:log", []byte("updated"), []byte("initial"), false); err != nil {
		return
	}
	root, err := filesystem.RevisionRoot(ctx, rev)
	if err != nil {
		return
	}
	changes, err := root.PathsChanged(ctx)
	if err != nil {
		return
	}
	history, err := root.NodeHistory(ctx, "/hello.txt", true)
	if err != nil {
		return
	}
	ch := changes["/hello.txt"]
	fmt.Printf("kind=%s valid=%v history=%d\n", ch.Kind, ch.Kind.Valid(), len(history))
	// Output: kind=add valid=true history=1
}

func ExampleChangeKind_Valid() {
	fmt.Println(fs.ChangeModify.Valid(), fs.ChangeKind("unknown").Valid())
	// Output: true false
}

func ExampleTxnRootInspector() {
	ctx := context.Background()
	directory, err := os.MkdirTemp("", "go-svn-fs-caps-")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(directory) }()

	repository, err := repos.Create(ctx, filepath.Join(directory, "repo"), repos.CreateOptions{})
	if err != nil {
		return
	}
	defer func() { _ = repository.Close() }()

	filesystem, err := fs.Open(ctx, repository.Path())
	if err != nil {
		return
	}
	if closer, ok := filesystem.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}

	_, hasUUIDSetter := filesystem.(fs.UUIDSetter)
	inst, hasInstance := filesystem.(fs.InstanceIdentifier)
	verifier, hasVerifier := filesystem.(fs.Verifier)

	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		return
	}
	defer func() { _ = txn.Abort(ctx) }()
	txnRoot, err := txn.Root(ctx)
	if err != nil {
		return
	}
	if err = txnRoot.MakeFile(ctx, "/doc.txt"); err != nil {
		return
	}
	if err = txnRoot.ApplyText(ctx, "/doc.txt", bytes.NewReader([]byte("hello\n"))); err != nil {
		return
	}
	inspector := txnRoot.(fs.TxnRootInspector)
	length, err := inspector.FileLength(ctx, "/doc.txt")
	if err != nil {
		return
	}

	r0, err := filesystem.RevisionRoot(ctx, 0)
	if err != nil {
		return
	}
	_, hasFilteredMergeinfo := r0.(fs.FilteredMergeinfoRoot)
	verifyErr := verifier.Verify(ctx, 0, 0)
	fmt.Printf("uuid=%v instance=%v verify=%v filtered=%v len=%d\n",
		hasUUIDSetter, hasInstance && inst.InstanceID() != "", hasVerifier && verifyErr == nil, hasFilteredMergeinfo, length)
	// Output: uuid=true instance=true verify=true filtered=true len=6
}
