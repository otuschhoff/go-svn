package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func TestCopyOptionalPristineVerification(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dst := createTestWorkingCopy(t)
	defer testutil.Close(t, dst)
	src, err := Create(ctx, t.TempDir(), CreateOptions{RepositoryRoot: dst.RepositoryRoot(), RepositoryUUID: dst.RepositoryUUID(), StorePristine: new(false)})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, src)
	data := []byte(strings.Repeat("source\n", 10000))
	sum, err := src.installPristineBytes(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	name := src.pristinePath(sum)
	if err = os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, []byte("corrupt"), workingFileMode); err != nil {
		t.Fatal(err)
	}
	if err = src.copyOptionalPristine(ctx, dst, sum); !errors.Is(err, svn.ErrChecksumMismatch) || errors.Unwrap(err) != nil {
		t.Fatalf("corrupt base: %v", err)
	}
	if _, err = os.Stat(dst.pristinePath(sum)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected destination: %v", err)
	}
	if err = os.WriteFile(name, data, workingFileMode); err != nil {
		t.Fatal(err)
	}
	if err = src.copyOptionalPristine(ctx, dst, sum); err != nil {
		t.Fatal(err)
	}
	pristine, err := dst.Pristine(ctx, sum)
	if err != nil || pristine.Size != int64(len(data)) || !pristine.MD5.Equal(svn.Sum(svn.ChecksumMD5, data)) {
		t.Fatalf("copied pristine: %+v, %v", pristine, err)
	}
	if files, readErr := os.ReadDir(filepath.Join(dst.RootPath(), ".svn", "tmp")); readErr != nil || len(files) != 0 {
		t.Fatalf("staging files: %v, %v", files, readErr)
	}
}

func TestCopyWithParentsCancellation(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	src, dst := filepath.Join(db.RootPath(), "src"), filepath.Join(db.RootPath(), "new", "dst")
	if err := db.Mkdir(t.Context(), src, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := db.CopyWithParents(ctx, src, dst, true, func(notify.Notify) { cancel() })
	if !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled copy: %v", err)
	}
	if _, err = os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled destination: %v", err)
	}
	if err = copyTree(dst, src, nil); !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "stat copy source ") {
		t.Fatalf("copy source error: %v", err)
	}
}
