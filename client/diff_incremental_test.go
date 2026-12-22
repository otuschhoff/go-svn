package client_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func TestWorkingPairPatchLimit(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	if _, err = c.Mucc(ctx, repo.URL(), []client.Action{{Kind: client.ActionPut, Path: "file", Content: []byte("base\n")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("base")}}); err != nil {
		t.Fatal(err)
	}
	checkout := func() client.DiffTarget {
		dir := filepath.Join(t.TempDir(), "wc")
		if _, checkoutErr := c.Checkout(ctx, repo.URL(), dir, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); checkoutErr != nil {
			t.Fatal(checkoutErr)
		}
		return client.DiffTarget{Target: dir, Revision: svn.Revision{Kind: svn.RevisionWorking}}
	}
	left, right := checkout(), checkout()
	const limit = 4 << 20
	tooLarge := errors.New("patch exceeds 4 MiB")
	diff := func(size int) (int, error) {
		data := append(bytes.Repeat([]byte("x"), size), '\n')
		if writeErr := os.WriteFile(filepath.Join(right.Target, "file"), data, 0o644); writeErr != nil {
			t.Fatal(writeErr)
		}
		var stage bytes.Buffer
		diffErr := c.Diff(ctx, left, right, diffSink(func(p []byte) (int, error) {
			if len(p) > limit-stage.Len() {
				return 0, tooLarge
			}
			return stage.Write(p)
		}), client.DiffOptions{Depth: svn.DepthInfinity})
		if diffErr != nil {
			return 0, diffErr
		}
		return stage.Len(), ctx.Err()
	}
	small, err := diff(1)
	if err != nil || small < 2 {
		t.Fatal(small, err)
	}
	for _, delta := range []int{-1, 0, 1} {
		n, err := diff(limit + delta - small + 1)
		if delta > 0 {
			if !errors.Is(err, tooLarge) || n != 0 {
				t.Fatalf("over limit: published %d: %v", n, err)
			}
		} else if err != nil || n != limit+delta {
			t.Fatalf("delta %d: published %d: %v", delta, n, err)
		}
	}
}

type measuredDiffSession struct {
	ra.Session
	reads *[]string
}

func (s measuredDiffSession) GetFile(ctx context.Context, p string, r svn.Revnum, w io.Writer, props bool) (svn.Revnum, svn.Props, error) {
	if w != nil {
		*s.reads = append(*s.reads, p)
	}
	return s.Session.GetFile(ctx, p, r, w, props)
}

type diffSink func([]byte) (int, error)

func (f diffSink) Write(p []byte) (int, error) { return f(p) }
func TestIncrementalDiff(t *testing.T) {
	ctx := t.Context()
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp)
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	for i := range 2 {
		actions := []client.Action{{Kind: client.ActionPut, Path: "a", Content: []byte{byte('a' + i)}}, {Kind: client.ActionPut, Path: "b", Content: []byte{byte('a' + i)}}}
		if i == 0 {
			actions = append(actions, client.Action{Kind: client.ActionPut, Path: "static", Content: bytes.Repeat([]byte("s"), 128<<10)})
		}
		if _, err := c.Mucc(ctx, repo.URL(), actions, client.MuccOptions{BaseRevision: svn.Revnum(i), RevisionProperties: svn.Props{"svn:log": []byte("edit")}}); err != nil {
			t.Fatal(err)
		}
	}
	var reads []string
	scheme := fmt.Sprintf("diffmeasure%p", repo)
	root := scheme + "://localhost/repo"
	ra.Register(scheme, func(_ context.Context, u *url.URL, _ *ra.Callbacks) (ra.Session, string, error) {
		s, e := ralocal.NewSession(repo, root, u.String())
		return measuredDiffSession{s, &reads}, "", e
	})
	target := func(n svn.Revnum) client.DiffTarget {
		return client.DiffTarget{Target: fmt.Sprintf("%s@%d", root, n), Revision: svn.Revision{Kind: svn.RevisionNumber, Number: n}}
	}
	opts := client.DiffOptions{Depth: svn.DepthInfinity}
	first := -1
	sink := diffSink(func(p []byte) (int, error) {
		if first < 0 {
			first = len(reads)
		}
		return len(p), nil
	})
	if err := c.Diff(ctx, target(1), target(2), sink, opts); err != nil {
		t.Fatal(err)
	}
	if first != 1 || fmt.Sprint(reads) != "[a b]" {
		t.Errorf("first write after %d reads, reads %v", first, reads)
	}
	// A different root cannot use a report. It must still emit before b.
	first, reads = -1, nil
	other := target(2)
	other.Target = repo.URL() + "@2"
	if err := c.Diff(ctx, target(1), other, sink, opts); err != nil || first != 1 {
		t.Errorf("unrelated first write after %d reads %v: %v", first, reads, err)
	}
	reads = nil
	count := 0
	if err := c.DiffSummarize(ctx, target(1), target(2), opts, func(s client.DiffSummary) error {
		if s.TextModified {
			count++
		}
		return nil
	}); err != nil || count != 2 || len(reads) != 0 {
		t.Errorf("summary %d reads %v err %v", count, reads, err)
	}
	stop := errors.New("stop summary")
	if err := c.DiffSummarize(ctx, target(1), target(2), opts, func(client.DiffSummary) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("callback error: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := c.Diff(canceled, target(1), target(2), diffSink(func(p []byte) (int, error) { cancel(); return len(p), nil }), opts); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
	if err := c.Diff(ctx, target(1), target(2), diffSink(func([]byte) (int, error) { return 0, nil }), opts); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("short write: %v", err)
	}
	if paths, err := filepath.Glob(filepath.Join(temp, "svn-diff-*")); err != nil || len(paths) != 0 {
		t.Errorf("leaked temps %v: %v", paths, err)
	}
}
