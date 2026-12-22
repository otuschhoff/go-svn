package svnsync

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/radav"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestDAVCommitRevprops(t *testing.T) {
	session := new(radav.Session)
	capable, err := session.HasCapability(t.Context(), ra.CapabilityCommitRevprops)
	check(t, err)
	props := svn.Props{"custom": []byte("one"), "custom:second": []byte("two")}
	if after := filter(props, capable, false); len(after) != 0 {
		t.Fatalf("%d unnecessary post-commit revprop writes", len(after))
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func memory(t *testing.T, id string, revisions ...svn.Props) ra.Session {
	t.Helper()
	url := "mem://" + id
	repo := inmem.NewRepository(url, id)
	for _, p := range revisions {
		repo.AddRevision(inmem.Revision{Root: inmem.Directory(), Props: p})
	}
	s, err := repo.Open(url)
	check(t, err)
	return s
}

// Partial replay may deliver nothing, not even open-root, for an entire revision.
type emptyReplay struct{ ra.Session }

func (s emptyReplay) ReplayRange(ctx context.Context, start, end, low svn.Revnum, deltas bool, begin func(svn.Revnum, svn.Props) (delta.Editor, error), finish func(svn.Revnum, svn.Props, delta.Editor) error) error {
	if low != 0 || !deltas {
		return svn.ErrIncorrectParams
	}
	for r := start; r <= end; r++ {
		p, err := s.RevProps(ctx, r)
		if err != nil {
			return err
		}
		ed, err := begin(r, p)
		if err != nil {
			return err
		}
		if err = finish(r, p, ed); err != nil {
			return err
		}
	}
	return nil
}

func mirror(t *testing.T) Mirror {
	return Mirror{Source: emptyReplay{memory(t, "source", svn.Props{"svn:log": []byte("a\rb"), "svn:author": []byte("alice"), "custom": {0xff}, lock: []byte("ignore")}, svn.Props{})}, Destination: memory(t, "dest")}
}

func prop(t *testing.T, s ra.Session, r svn.Revnum, k string) string {
	t.Helper()
	v, ok, err := s.RevProp(t.Context(), r, k)
	check(t, err)
	if !ok {
		return "<absent>"
	}
	return string(v)
}

func privateDestination(t *testing.T, repo *repos.Repository) ra.Session {
	t.Helper()
	s, err := ralocal.NewSession(repo.WithRevpropHooks(false, false), repo.URL(), repo.URL())
	check(t, err)
	t.Cleanup(func() { testutil.Close(t, s) })
	s.SetUser("mirror")
	return s
}

func TestHooklessMirror(t *testing.T) {
	t.Setenv("PATH", "")
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "dst"), repos.CreateOptions{})
	check(t, err)
	m := mirror(t)
	m.Destination = privateDestination(t, repo)
	check(t, m.Init(ctx, false))
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	m.Notify = func(msg string) {
		if msg == "Committed revision 1.\n" {
			cancel()
		}
	}
	if syncErr := m.Sync(interrupted); !errors.Is(syncErr, context.Canceled) || prop(t, m.Destination, 0, copying) != "1" || prop(t, m.Destination, 0, lock) != "<absent>" {
		t.Fatal("interruption or lock cleanup failed", syncErr)
	}
	m = Mirror{Source: m.Source, Destination: privateDestination(t, repo)}
	check(t, m.Sync(ctx))
	if prop(t, m.Destination, 0, last) != "2" || prop(t, m.Destination, 1, "custom") != "\xff" {
		t.Fatal("incomplete recovery")
	}
	check(t, m.Source.ChangeRevProp(ctx, 1, "custom", []byte{}, nil, true))
	check(t, m.CopyRevProps(ctx, 0, svn.InvalidRevnum))
	if prop(t, m.Destination, 1, "custom") != "" || prop(t, m.Destination, 0, lock) != "<absent>" {
		t.Fatal("copy or lock cleanup failed")
	}
	ordinary, _, err := ra.Open(ctx, repo.URL(), nil)
	check(t, err)
	defer testutil.Close(t, ordinary)
	if err := ordinary.ChangeRevProp(ctx, 0, lock, []byte("other"), nil, false); !errors.Is(err, svn.ErrReposDisabledFeature) {
		t.Fatalf("file URL inherited hook settings: %v", err)
	}
}

func TestMirror(t *testing.T) {
	ctx := t.Context()
	m := mirror(t)
	dst := m.Destination
	var log strings.Builder
	m.Notify = func(s string) { log.WriteString(s) }
	if _, err := Info(ctx, dst); !errors.Is(err, svn.ErrBadURL) {
		t.Fatal("uninitialized:", err)
	}
	check(t, m.Init(ctx, false))
	if err := m.Init(ctx, false); !errors.Is(err, svn.Code(22)) {
		t.Fatal("double init:", err)
	}
	check(t, m.Sync(ctx))
	info, err := Info(ctx, dst)
	check(t, err)
	if info != (Metadata{"mem://source", "source", 2}) {
		t.Fatal(info)
	}
	for k, want := range map[string]string{"svn:log": "a\nb", "svn:author": "alice", "custom": "\xff", lock: "<absent>", "svn:date": "<absent>"} {
		if v := prop(t, dst, 1, k); v != want {
			t.Errorf("%s: %q", k, v)
		}
	}
	if prop(t, dst, 2, "svn:log") != "<absent>" || prop(t, dst, 0, copying) != "<absent>" || !strings.Contains(log.String(), "1 rev-props, 0 node-props") {
		t.Fatal(log.String())
	}
	log.Reset()
	check(t, m.Sync(ctx))
	if log.Len() != 0 {
		t.Fatal(log.String())
	}
	if m.Init(ctx, false) == nil {
		t.Fatal("non-empty accepted")
	}
	check(t, m.Init(ctx, true))
	check(t, m.Source.ChangeRevProp(ctx, 1, "custom", nil, nil, true))
	check(t, m.Source.ChangeRevProp(ctx, 2, "empty", []byte{}, nil, true))
	m.SkipUnchanged = true
	check(t, m.CopyRevProps(ctx, 1, 1))
	if prop(t, dst, 1, "custom") != "<absent>" || prop(t, dst, 2, "empty") != "<absent>" {
		t.Fatal("single revision")
	}
	check(t, m.CopyRevProps(ctx, svn.InvalidRevnum, 0))
	if prop(t, dst, 2, "empty") != "" || prop(t, dst, 0, last) != "2" {
		t.Fatal("reverse range")
	}
	if m.CopyRevProps(ctx, 0, 3) == nil {
		t.Fatal("unsynchronized revision accepted")
	}
	m.Source = memory(t, "other")
	if m.Sync(ctx) == nil || m.Init(ctx, true) == nil {
		t.Fatal("wrong source accepted")
	}
}

func TestRecovery(t *testing.T) {
	ctx := t.Context()
	m := mirror(t)
	dst := m.Destination
	check(t, m.Init(ctx, false))
	set := func(k, v string) { check(t, dst.ChangeRevProp(ctx, 0, k, []byte(v), nil, true)) }
	set(copying, "1") // Interrupted before committing the first revision.
	check(t, m.Sync(ctx))
	if prop(t, dst, 1, "svn:log") != "a\nb" || prop(t, dst, 0, copying) != "<absent>" {
		t.Fatal("pending revision not replayed")
	}
	set(last, "1")
	if err := m.Sync(ctx); err == nil || !strings.Contains(err.Error(), "Destination HEAD (2)") {
		t.Fatal(err)
	}
	for _, v := range []string{"0", "3", "junk"} {
		set(copying, v)
		if m.Sync(ctx) == nil {
			t.Fatal(v)
		}
	}
	set(copying, "2")
	check(t, dst.ChangeRevProp(ctx, 2, "stray", []byte("x"), nil, true))
	check(t, m.Sync(ctx))
	if prop(t, dst, 2, "stray") != "<absent>" || prop(t, dst, 0, last) != "2" {
		t.Fatal("unfinished post-commit")
	}
	set(copying, "2")
	check(t, m.Sync(ctx))
	if prop(t, dst, 0, copying) != "<absent>" {
		t.Fatal("checkpoint cleanup")
	}
}

type noCapabilities struct{ ra.Session }

func (noCapabilities) HasCapability(context.Context, ra.Capability) (bool, error) { return false, nil }

func TestCapabilitiesAndLocks(t *testing.T) {
	ctx := t.Context()
	m := mirror(t)
	dst := m.Destination
	m.Destination = noCapabilities{dst}
	if err := m.Init(ctx, false); !errors.Is(err, svn.ErrUnsupportedFeature) {
		t.Fatal("unprotected write:", err)
	}
	m.Destination = dst
	check(t, m.Source.Reparent(ctx, "mem://source/trunk"))
	m.Source = noCapabilities{m.Source}
	if err := m.Init(ctx, false); !errors.Is(err, svn.ErrRAPartialReplayNotSupported) {
		t.Fatal(err)
	}
	m.Source = mirror(t).Source
	check(t, dst.ChangeRevProp(ctx, 0, lock, []byte("stale"), nil, false))
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	m.Notify = func(string) { cancel() }
	if !errors.Is(m.Init(wait, false), context.Canceled) || prop(t, dst, 0, lock) != "stale" {
		t.Fatal("lock wait")
	}
	m.StealLock = true
	check(t, m.Init(ctx, false))
	if prop(t, dst, 0, lock) != "<absent>" {
		t.Fatal("stale lock")
	}
	err := m.run(ctx, func(*operation) error { return dst.ChangeRevProp(ctx, 0, lock, []byte("other"), nil, true) })
	if !errors.Is(err, svn.ErrFSPropBasevalueMismatch) || prop(t, dst, 0, lock) != "other" {
		t.Fatal("released someone else's lock", err)
	}
	m.DisableLocking, m.StealLock = true, false
	check(t, m.Sync(ctx))
	if prop(t, dst, 0, lock) != "other" {
		t.Fatal("external lock")
	}
}

func TestNormalize(t *testing.T) {
	o := operation{}
	p := svn.Props{"svn:log": []byte("a\r\nb\rc"), "binary": {0xff, '\r'}}
	check(t, o.normalizeRevProps(p))
	if string(p["svn:log"]) != "a\nb\nc" || o.normalizedRev != 1 || !bytes.Equal(p["binary"], []byte{0xff, '\r'}) {
		t.Fatal(p)
	}
	p = svn.Props{"svn:log": {0xa1}}
	if o.normalizeRevProps(p) == nil {
		t.Fatal("invalid UTF-8")
	}
	o.SourcePropEncoding = "ISO-8859-3"
	check(t, o.normalizeRevProps(p))
	if string(p["svn:log"]) != "Ħ" {
		t.Fatal(p)
	}
	v, err := removeR0([]byte("/a:0\n/b:0*\n/c:0-1\n/d:0-1*,4\n/e:0-10\n/f:0*,2\n/g:h:0,3\n"))
	check(t, err)
	if string(v) != "/c:1\n/d:1*,4\n/e:1-10\n/f:2\n/g:h:3" {
		t.Fatal(string(v))
	}
	if _, err := removeR0([]byte("bad")); !errors.Is(err, svn.ErrMergeinfoParseError) {
		t.Fatal(err)
	}
}

func TestEditor(t *testing.T) {
	ctx := t.Context()
	m := mirror(t)
	ed, err := m.Destination.GetCommitEditor(ctx, svn.Props{}, nil, false, nil)
	check(t, err)
	e := editor{Editor: ed, operation: &operation{Mirror: m, ctx: ctx}}
	src := &delta.CopySource{Path: "/a% b", Rev: 1}
	if v := e.copyFrom(src); v.Path != "mem://dest/a%25%20b" || v.Rev != 1 || src.Path != "/a% b" {
		t.Fatal(v)
	}
	root, err := e.OpenRoot(ctx, 0)
	check(t, err)
	d, err := root.AddDirectory(ctx, "d", nil)
	check(t, err)
	check(t, d.ChangeProp(ctx, "svn:mergeinfo", []byte("/a:0-2\r\n")))
	f, err := d.AddFile(ctx, "d/f", nil)
	check(t, err)
	check(t, f.ChangeProp(ctx, "svn:wc:ignored", []byte("x")))
	check(t, f.ChangeProp(ctx, "svn:externals", []byte("x\r")))
	check(t, f.ChangeProp(ctx, "svn:externals", nil))
	check(t, f.Close(ctx, nil))
	check(t, d.Close(ctx))
	check(t, root.Close(ctx))
	check(t, e.CloseEdit(ctx))
	if !e.adjusted || e.normalizedNode != 2 {
		t.Fatal(e.normalizedNode)
	}
	_, _, props, err := m.Destination.GetDir(ctx, "d", 1, 0)
	check(t, err)
	if string(props["svn:mergeinfo"]) != "/a:1-2" {
		t.Fatal(props)
	}
}

func TestReplayCommitCallbackError(t *testing.T) {
	ctx := t.Context()
	op := &operation{Mirror: mirror(t), ctx: ctx}
	want := errors.New("commit callback failed")
	ed, err := op.Destination.GetCommitEditor(ctx, nil, nil, false, func(*ra.CommitInfo) error { return want })
	check(t, err)
	p := replay{operation: op, next: 1, active: &editor{Editor: ed, operation: op}}
	if got := p.finish(1, nil, p.active); got != want { //nolint:errorlint // A wrapper would break callback error identity.
		t.Fatalf("commit callback error changed: got %T %v, want %T %v", got, got, want, want)
	}
}
