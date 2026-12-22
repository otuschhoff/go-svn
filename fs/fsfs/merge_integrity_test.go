package fsfs

import (
	"net/url"
	"os/exec"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestConcurrentDeleteReplaceCopy(t *testing.T) {
	ctx := t.Context()
	f := concurrentRepo(t)
	seed, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r, err := seed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/gone", "/old", "/source"} {
		if makeFileErr := r.MakeFile(ctx, p); makeFileErr != nil {
			t.Fatal(makeFileErr)
		}
		if applyTextErr := r.ApplyText(ctx, p, strings.NewReader(p)); applyTextErr != nil {
			t.Fatal(applyTextErr)
		}
	}
	if _, commitErr := seed.Commit(ctx, nil, false); commitErr != nil {
		t.Fatal(commitErr)
	}
	a, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r, err = a.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/gone", "/old"} {
		if deleteErr := r.Delete(ctx, p); deleteErr != nil {
			t.Fatal(deleteErr)
		}
	}
	if copyErr := r.Copy(ctx, 1, "/source", "/old"); copyErr != nil {
		t.Fatal(copyErr)
	}
	done := make(chan error, 1)
	go func() {
		b, e := f.BeginTxn(ctx, 1)
		if e == nil {
			br, rootErr := b.Root(ctx)
			e = rootErr
			if e == nil {
				e = br.MakeFile(ctx, "/other")
			}
		}
		if e == nil {
			_, e = b.Commit(ctx, nil, false)
		}
		done <- e
	}()
	if mergeErr := <-done; mergeErr != nil {
		t.Fatal(mergeErr)
	}
	if _, lookPathErr := exec.LookPath("svnmucc"); lookPathErr == nil {
		target := url.URL{Scheme: "file", Path: f.path + "/external"}
		if out, combinedOutputErr := testutil.SVNCommand(ctx, "svnmucc", "-m", "interleaved", "mkdir", target.String()).CombinedOutput(); combinedOutputErr != nil {
			t.Fatalf("svnmucc: %v: %s", combinedOutputErr, out)
		}
	}
	rev, err := a.Commit(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	head, err := f.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatal(err)
	}
	if kind, err := head.CheckPath(ctx, "/gone"); err != nil || kind != svn.NodeNone {
		t.Errorf("deleted node: %v %v", kind, err)
	}
	var got strings.Builder
	if err := head.FileContents(ctx, "/old", &got); err != nil || got.String() != "/source" {
		t.Errorf("copy: %q %v", got.String(), err)
	}
}
