package dav

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/radav"
	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkDAVReadOptionsAndGetDir(b *testing.B) {
	ctx := b.Context()
	h := &Handler{
		ParentPath: fixture(b),
		User:       func(*http.Request) string { return "alice" },
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	sess, _, err := ra.Open(ctx, srv.URL+"/basic", &ra.Callbacks{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = sess.Close() }()

	b.ReportAllocs()
	for b.Loop() {
		if _, err := sess.LatestRevision(ctx); err != nil {
			b.Fatal(err)
		}
		if _, _, _, err := sess.GetDir(ctx, "trunk", 4, svn.DirentAll); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDAVHTTPv2Commit(b *testing.B) {
	ctx := b.Context()
	h := &Handler{
		ParentPath: fixture(b),
		User:       func(*http.Request) string { return "alice" },
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	sess, _, err := ra.Open(ctx, srv.URL+"/basic", &ra.Callbacks{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = sess.Close() }()

	payload := []byte(strings.Repeat("line\n", 40))
	b.ReportAllocs()
	var seq int
	for b.Loop() {
		seq++
		ed, err := sess.GetCommitEditor(ctx, svn.Props{props.Log: []byte("bench")}, nil, false, nil)
		if err != nil {
			b.Fatal(err)
		}
		rEd, err := ed.OpenRoot(ctx, svn.InvalidRevnum)
		if err != nil {
			b.Fatal(err)
		}
		dEd, err := rEd.OpenDirectory(ctx, "trunk", svn.InvalidRevnum)
		if err != nil {
			b.Fatal(err)
		}
		fEd, err := dEd.AddFile(ctx, fmt.Sprintf("trunk/f-%d.txt", seq), nil)
		if err != nil {
			b.Fatal(err)
		}
		wh, err := fEd.ApplyTextDelta(ctx, nil)
		if err != nil {
			b.Fatal(err)
		}
		sum, err := delta.SendContents(payload, wh)
		if err != nil {
			b.Fatal(err)
		}
		if err = fEd.Close(ctx, &sum); err != nil {
			b.Fatal(err)
		}
		if err = dEd.Close(ctx); err != nil {
			b.Fatal(err)
		}
		if err = rEd.Close(ctx); err != nil {
			b.Fatal(err)
		}
		if err = ed.CloseEdit(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
