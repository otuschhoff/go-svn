package svnproto

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCommitProps(t *testing.T) {
	for _, tc := range []struct {
		items []rasvn.Item
		want  svn.Props
	}{
		{nil, svn.Props{"svn:log": []byte("legacy")}},
		{[]rasvn.Item{}, svn.Props{}},
		{[]rasvn.Item{rasvn.List(str("svn:log"), str("table")), rasvn.List(str("empty"), str("")), rasvn.List(str("svn:author"), str("forged")), rasvn.List(str("svn:txn-user-agent"), str("agent")), rasvn.List(str("svn:txn-client-compat-version"), str("1.15"))}, svn.Props{"svn:log": []byte("table"), "empty": {}, "svn:txn-user-agent": []byte("agent"), "svn:txn-client-compat-version": []byte("1.15")}},
	} {
		got, err := commitProps(t.Context(), "legacy", tc.items)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("got %#v, %v; want %#v", got, err, tc.want)
		}
	}
}

func TestCommitTokens(t *testing.T) {
	for _, bad := range []rasvn.Item{str(""), rasvn.List(), rasvn.List(str("file")), rasvn.List(str("../file"), str("token"))} {
		if _, err := commitTokens(t.Context(), []rasvn.Item{bad}); !errors.Is(err, svn.ErrRASvnMalformedData) {
			t.Fatalf("%v: %v", bad, err)
		}
	}
	tokens, err := commitTokens(t.Context(), []rasvn.Item{rasvn.List(str("d/./file"), str("token"))})
	if err != nil || tokens["d/file"] != "token" {
		t.Fatalf("%v: %v", tokens, err)
	}
}

func TestCommitWire(t *testing.T) {
	s := newServer(t)
	ctx := t.Context()
	msg := strings.Repeat("x", 200<<10)
	input := hello + "( EXTERNAL ( ) ) " +
		"( commit ( 204800:" + msg + " ) ) ( open-root ( ( 0 ) 1:r ) ) ( add-dir ( 1:d 1:r 1:d ( ) ) ) ( close-dir ( 1:d ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) " +
		"( commit ( 0: ( ) true ) ) ( abort-edit ( ) ) ( get-latest-rev ( ) ) "
	var out bytes.Buffer
	c := connection{reader: rasvn.NewReader(strings.NewReader(input)), writer: rasvn.NewWriter(&out), tunnelUser: "alice"}
	if err := c.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c.session)
	out.Reset()
	if err := c.commands(ctx); err != nil {
		t.Fatal(err)
	}
	const trivial = "( success ( ( ) 0: ) ) "
	const ok = "( success ( ) ) "
	if !strings.HasPrefix(out.String(), trivial+ok+ok+trivial+"( 1 ( ") || !strings.HasSuffix(out.String(), "( 5:alice ) ( ) ) "+trivial+ok+ok+trivial+"( success ( 1 ) ) ") {
		t.Fatal(out.String())
	}
	props, err := c.session.RevProps(ctx, 1)
	if err != nil || string(props["svn:log"]) != msg {
		t.Fatalf("%v: %v", props, err)
	}
}

func TestStaleDeleteWire(t *testing.T) {
	s := newServer(t)
	ctx := t.Context()
	input := hello + "( EXTERNAL ( ) ) " +
		"( commit ( 0: ) ) ( open-root ( ( 0 ) 1:r ) ) ( add-dir ( 1:d 1:r 1:d ( ) ) ) ( close-dir ( 1:d ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) " +
		"( commit ( 0: ) ) ( open-root ( ( 1 ) 1:r ) ) ( delete-entry ( 1:d ( 0 ) 1:r ) ) ( abort-edit ( ) ) "
	var out bytes.Buffer
	c := connection{reader: rasvn.NewReader(strings.NewReader(input)), writer: rasvn.NewWriter(&out), tunnelUser: "alice"}
	if err := c.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c.session)
	if err := c.commands(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Directory '/d' is out of date") {
		t.Fatal(out.String())
	}
}

func TestChangeRevPropWire(t *testing.T) {
	s := newServer(t)
	ctx := t.Context()
	var out bytes.Buffer
	c := connection{reader: rasvn.NewReader(strings.NewReader(hello + "( EXTERNAL ( ) ) ")), writer: rasvn.NewWriter(&out), tunnelUser: "alice"}
	if err := c.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c.session)
	out.Reset()
	c.reader = rasvn.NewReader(strings.NewReader("( change-rev-prop2 ( 0 1:p ( 0: ) ( true ) ) ) "))
	if err := c.commands(ctx); err != nil || !strings.Contains(out.String(), "165006") {
		t.Fatalf("missing pre-hook: %v %s", err, out.String())
	}
	testutil.InstallAcceptingHook(t, filepath.Join(s.Locator.Root, "repo"), "pre-revprop-change")
	for _, tc := range []struct {
		wire    string
		present bool
	}{
		{"( change-rev-prop ( 0 1:p 0: ) ) ", true},
		{"( change-rev-prop ( 0 1:p ) ) ", false},
		{"( change-rev-prop2 ( 0 1:p ( 0: ) ( false ) ) ) ", true},
		{"( change-rev-prop2 ( 0 1:p ( ) ( false 0: ) ) ) ", false},
	} {
		out.Reset()
		c.reader = rasvn.NewReader(strings.NewReader(tc.wire))
		if err := c.commands(ctx); err != nil {
			t.Fatal(err)
		}
		if out.String() != "( success ( ( ) 0: ) ) ( success ( ) ) " {
			t.Fatalf("%s: %s", tc.wire, out.String())
		}
		_, found, err := c.session.RevProp(ctx, 0, "p")
		if err != nil || found != tc.present {
			t.Fatalf("%s: %v %v", tc.wire, found, err)
		}
	}
	out.Reset()
	c.reader = rasvn.NewReader(strings.NewReader("( change-rev-prop2 ( 0 1:p ( ) ( true 0: ) ) ) "))
	if err := c.commands(ctx); err != nil || !strings.HasPrefix(out.String(), "( failure ") || !strings.Contains(out.String(), "cannot both be set") {
		t.Fatalf("%v %s", err, out.String())
	}
}

type errOpenCommitEditor struct{ delta.Editor }

func (errOpenCommitEditor) OpenRoot(context.Context, svn.Revnum) (delta.DirEditor, error) {
	return nil, svn.ErrFSTxnOutOfDate
}

type errChildCommitDir struct{ delta.DirEditor }

func (errChildCommitDir) AddDirectory(context.Context, string, *delta.CopySource) (delta.DirEditor, error) {
	return nil, svn.ErrFSTxnOutOfDate
}

func (errChildCommitDir) AddFile(context.Context, string, *delta.CopySource) (delta.FileEditor, error) {
	return nil, svn.ErrFSTxnOutOfDate
}

func TestCommitEditorUntypedNilAndSortedPropItems(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ce := &commitEditor{Editor: errOpenCommitEditor{}}
	if root, err := ce.OpenRoot(ctx, 0); !errors.Is(err, svn.ErrFSTxnOutOfDate) || root != nil {
		t.Fatalf("OpenRoot = (%#v, %v), want (nil, ErrFSTxnOutOfDate)", root, err)
	}
	dir := commitDir{DirEditor: errChildCommitDir{}}
	if sub, err := dir.AddDirectory(ctx, "d", nil); !errors.Is(err, svn.ErrFSTxnOutOfDate) || sub != nil {
		t.Fatalf("AddDirectory = (%#v, %v), want (nil, ErrFSTxnOutOfDate)", sub, err)
	}
	if file, err := dir.AddFile(ctx, "f", nil); !errors.Is(err, svn.ErrFSTxnOutOfDate) || file != nil {
		t.Fatalf("AddFile = (%#v, %v), want (nil, ErrFSTxnOutOfDate)", file, err)
	}

	items := propItems(svn.Props{"z": []byte("3"), "a": []byte("1"), "m": []byte("2")})
	got := []string{string(items[0].List[0].String), string(items[1].List[0].String), string(items[2].List[0].String)}
	if !reflect.DeepEqual(got, []string{"a", "m", "z"}) {
		t.Fatalf("propItems order = %v, want [a m z]", got)
	}
}
