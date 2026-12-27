package svnsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/radav"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/dav"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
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
	if err = m.Sync(interrupted); !errors.Is(err, context.Canceled) || prop(t, m.Destination, 0, copying) != "1" || prop(t, m.Destination, 0, lock) != "<absent>" {
		t.Fatal("interruption or lock cleanup failed", err)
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
	if err = ordinary.ChangeRevProp(ctx, 0, lock, []byte("other"), nil, false); !errors.Is(err, svn.ErrReposDisabledFeature) {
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
	check(t, m.Sync(ctx))
	set := func(k, v string) { check(t, dst.ChangeRevProp(ctx, 0, k, []byte(v), nil, true)) }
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
	err := m.run(ctx, func(ctx context.Context, _ *operation) error {
		return dst.ChangeRevProp(ctx, 0, lock, []byte("other"), nil, true)
	})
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
	v, err = removeR0([]byte("/a:0-0\n/b:0-0*\n/c:0-0,5\n/d:0-0*,7\n"))
	check(t, err)
	if string(v) != "/c:5\n/d:7" {
		t.Fatalf("0-0 ranges: got %q, want %q", v, "/c:5\n/d:7")
	}
	// Mergeinfo without r0 must be returned byte-for-byte untouched.
	untouched := []byte("/a:2-5\n/b:10*\n")
	v, err = removeR0(untouched)
	check(t, err)
	if !bytes.Equal(v, untouched) {
		t.Fatalf("no-r0 mergeinfo modified: got %q, want %q", v, untouched)
	}
	if _, badErr := removeR0([]byte("bad")); !errors.Is(badErr, svn.ErrMergeinfoParseError) {
		t.Fatal(badErr)
	}
	// normalize handles nil count, undefined ISO-8859-3 bytes, and mixed CR/CRLF.
	o.SourcePropEncoding = ""
	norm, err := o.normalize([]byte("a\r\nb\r\r\nc\r"), nil)
	check(t, err)
	if string(norm) != "a\nb\n\nc\n" {
		t.Fatalf("normalizeLineEndings: got %q", norm)
	}
	o.SourcePropEncoding = encodingISO8859_3
	if _, isoErr := o.normalize([]byte{0xa5}, nil); isoErr == nil {
		t.Fatal("expected error for undefined ISO-8859-3 byte 0xa5")
	}
}

func TestReplayAndPropCancellationEdgeCases(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	o := &operation{Mirror: mirror(t)}
	if err := o.writeProps(ctx, 0, svn.Props{"k": []byte("v")}, nil, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("writeProps canceled = %v, want context.Canceled", err)
	}
	if err := o.deleteExtraProps(ctx, 1, svn.Props{"k": []byte("v")}, svn.Props{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("deleteExtraProps canceled = %v, want context.Canceled", err)
	}
	p := replay{operation: o, next: 2}
	if _, err := p.begin(t.Context(), 3, nil); !errors.Is(err, svn.ErrIncompleteData) {
		t.Fatalf("begin unexpected rev = %v, want ErrIncompleteData", err)
	}
	if err := p.finish(t.Context(), 2, nil, nil); !errors.Is(err, svn.ErrIncompleteData) {
		t.Fatalf("finish nil editor = %v, want ErrIncompleteData", err)
	}
}

func TestEditor(t *testing.T) {
	ctx := t.Context()
	m := mirror(t)
	ed, err := m.Destination.GetCommitEditor(ctx, svn.Props{}, nil, false, nil)
	check(t, err)
	e := editor{Editor: ed, operation: &operation{Mirror: m}}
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

func seedOversizedPropSourceRepo(ctx context.Context, t *testing.T, srcDir string, largeMergeinfo []byte, overlongRaw, overlongColon string) {
	t.Helper()
	srcRepo, err := repos.Create(ctx, srcDir, repos.CreateOptions{})
	check(t, err)
	defer testutil.Close(t, srcRepo)

	// Revision 1: directory + file with >128 KiB svn:mergeinfo value and custom revprop.
	txn1, err := srcRepo.BeginTxnForCommit(ctx, repos.CommitOptions{
		Properties: svn.Props{
			"svn:log":     []byte("rev1"),
			"custom:rev1": []byte("v1"),
		},
	})
	check(t, err)
	root1, err := txn1.Root(ctx)
	check(t, err)
	check(t, root1.MakeDir(ctx, "/trunk"))
	check(t, root1.MakeFile(ctx, "/trunk/file.txt"))
	check(t, root1.ApplyText(ctx, "/trunk/file.txt", strings.NewReader("hello\n")))
	check(t, root1.ChangeNodeProp(ctx, "/trunk/file.txt", "svn:mergeinfo", largeMergeinfo))
	_, err = srcRepo.CommitTxn(ctx, txn1, repos.CommitOptions{})
	check(t, err)

	// Revision 2: second file + out-of-band >64 KiB raw, >5,040-colon, and non-XML
	// revprop names alongside valid revprops.
	txn2, err := srcRepo.BeginTxnForCommit(ctx, repos.CommitOptions{
		Properties: svn.Props{
			"svn:log":      []byte("rev2"),
			"visible:rev2": []byte("v2"),
			"odd name":     []byte("non-xml"),
			overlongRaw:    []byte("raw-omit"),
			overlongColon:  []byte("colon-omit"),
		},
	})
	check(t, err)
	root2, err := txn2.Root(ctx)
	check(t, err)
	check(t, root2.MakeFile(ctx, "/trunk/file2.txt"))
	check(t, root2.ApplyText(ctx, "/trunk/file2.txt", strings.NewReader("world\n")))
	_, err = srcRepo.CommitTxn(ctx, txn2, repos.CommitOptions{})
	check(t, err)
}

func TestMirrorSyncWithOversizedRevPropNamesOverDAVAndFile(t *testing.T) {
	ctx := t.Context()
	var mergeBuf strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&mergeBuf, "/branches/feature-%04d:1-10\n", i)
	}
	largeMergeinfo := []byte(mergeBuf.String())
	colon7k := "a" + strings.Repeat(":a", 3500)                          // 7 KiB multi-colon (~49 KiB expanded; < 8 KiB Windows cmd.exe argv limit)
	raw70k := strings.Repeat("a", 70000)                                 // 70 KiB raw (synced at commit via create-txn-with-props skel)
	overCeilingRaw := strings.Repeat("a", davxml.MaxPropertyTagRawBytes) // >256 KiB DoS ceiling

	srcDir := filepath.Join(t.TempDir(), "src")
	seedOversizedPropSourceRepo(ctx, t, srcDir, largeMergeinfo, raw70k, colon7k)

	t.Run("DAV source to DAV mirror preserves multi-colon and 70 KiB raw revprops losslessly", func(t *testing.T) {
		dstDir := filepath.Join(t.TempDir(), "dav-dst")
		dstRepo, err := repos.Create(ctx, dstDir, repos.CreateOptions{})
		check(t, err)
		defer testutil.Close(t, dstRepo)
		testutil.InstallAcceptingHook(t, dstDir, "pre-revprop-change")

		srcSrv := httptest.NewServer(&dav.Handler{RootPath: srcDir, MountPath: "/src", User: func(*http.Request) string { return "syncer" }})
		defer srcSrv.Close()
		dstSrv := httptest.NewServer(&dav.Handler{RootPath: dstDir, MountPath: "/dst", User: func(*http.Request) string { return "syncer" }})
		defer dstSrv.Close()

		davSrc, _, err := ra.Open(ctx, srcSrv.URL+"/src", nil)
		check(t, err)
		defer testutil.Close(t, davSrc)
		davDst, _, err := ra.Open(ctx, dstSrv.URL+"/dst", nil)
		check(t, err)
		defer testutil.Close(t, davDst)

		m := Mirror{Source: davSrc, Destination: davDst, SkipUnchanged: true}
		check(t, m.Init(ctx, false))
		check(t, m.Sync(ctx))
		check(t, m.CopyRevProps(ctx, 0, svn.InvalidRevnum))

		info, err := Info(ctx, davDst)
		check(t, err)
		if info.LastMerged != 2 {
			t.Fatalf("DAV mirror LastMerged = %d, want 2", info.LastMerged)
		}
		var content bytes.Buffer
		_, fileProps, err := davDst.GetFile(ctx, "trunk/file.txt", 2, &content, true)
		check(t, err)
		if content.String() != "hello\n" || !bytes.Equal(fileProps["svn:mergeinfo"], largeMergeinfo) {
			t.Fatalf("DAV mirror file/mergeinfo mismatch: body=%q mergeinfoLen=%d", content.String(), len(fileProps["svn:mergeinfo"]))
		}
		rev2Props, err := davDst.RevProps(ctx, 2)
		check(t, err)
		if string(rev2Props["visible:rev2"]) != "v2" ||
			string(rev2Props[raw70k]) != "raw-omit" ||
			string(rev2Props[colon7k]) != "colon-omit" {
			t.Fatalf("DAV mirror did not preserve 70 KiB raw / multi-colon revprops losslessly")
		}
		diskRev2, err := dstRepo.RevisionProps(ctx, 2)
		check(t, err)
		if _, exists := diskRev2["odd name"]; exists {
			t.Fatal("DAV->DAV mirror unexpectedly stored non-XML key 'odd name'")
		}

		// Verify file:// -> HTTPv2 DAV Sync preserves non-XML skel revprops ("odd name")
		// via create-txn-with-props, matching Apache svnsync 1.15.0.
		fileToDAVDir := filepath.Join(t.TempDir(), "file-to-dav-dst")
		fileToDAVRepo, err := repos.Create(ctx, fileToDAVDir, repos.CreateOptions{})
		check(t, err)
		defer testutil.Close(t, fileToDAVRepo)
		testutil.InstallAcceptingHook(t, fileToDAVDir, "pre-revprop-change")
		fileToDAVSrv := httptest.NewServer(&dav.Handler{RootPath: fileToDAVDir, MountPath: "/dst", User: func(*http.Request) string { return "syncer" }})
		defer fileToDAVSrv.Close()

		srcFileURL, err := svnpath.DirentToFileURL(srcDir)
		check(t, err)
		fileSrcSess, _, err := ra.Open(ctx, srcFileURL, nil)
		check(t, err)
		defer testutil.Close(t, fileSrcSess)
		davDstSess, _, err := ra.Open(ctx, fileToDAVSrv.URL+"/dst", nil)
		check(t, err)
		defer testutil.Close(t, davDstSess)

		fileToDAVMirror := Mirror{Source: fileSrcSess, Destination: davDstSess}
		check(t, fileToDAVMirror.Init(ctx, false))
		check(t, fileToDAVMirror.Sync(ctx))
		fileToDAVDiskRev2, err := fileToDAVRepo.RevisionProps(ctx, 2)
		check(t, err)
		if string(fileToDAVDiskRev2["odd name"]) != "non-xml" {
			t.Fatalf("file://->HTTPv2 DAV Sync did not preserve skel 'odd name' revprop: %v", fileToDAVDiskRev2)
		}
	})

	t.Run("DAV CopyRevProps fails explicitly above 256 KiB ceiling instead of deleting mirror revprops", func(t *testing.T) {
		overSrcDir := filepath.Join(t.TempDir(), "over-src")
		seedOversizedPropSourceRepo(ctx, t, overSrcDir, largeMergeinfo, overCeilingRaw, colon7k)

		dstDir := filepath.Join(t.TempDir(), "file-dst")
		dstRepo, err := repos.Create(ctx, dstDir, repos.CreateOptions{})
		check(t, err)
		defer testutil.Close(t, dstRepo)

		// Also verify single-slash file:/abs/path opens via ra.Open and returns canonical file:/// URL.
		singleSlashSrcURL := "file:" + filepath.ToSlash(overSrcDir)
		if !strings.HasPrefix(filepath.ToSlash(overSrcDir), "/") {
			singleSlashSrcURL = "file:/" + filepath.ToSlash(overSrcDir)
		}
		fileSrc, corrected, err := ra.Open(ctx, singleSlashSrcURL, nil)
		check(t, err)
		defer testutil.Close(t, fileSrc)
		if !strings.HasPrefix(corrected, "file:///") {
			t.Fatalf("file:/ single-slash corrected URL = %q, want file:///...", corrected)
		}
		dstURL, err := svnpath.DirentToFileURL(dstDir)
		check(t, err)
		fileDst, err := ralocal.NewSession(dstRepo.WithRevpropHooks(false, false), dstURL, dstURL)
		check(t, err)
		defer testutil.Close(t, fileDst)

		// 1) Initial file:// -> file:// sync replicates overCeilingRaw (>256 KiB) verbatim onto dst.
		fileMirror := Mirror{Source: fileSrc, Destination: fileDst}
		check(t, fileMirror.Init(ctx, false))
		check(t, fileMirror.Sync(ctx))
		rev2Before, err := fileDst.RevProps(ctx, 2)
		check(t, err)
		if string(rev2Before[overCeilingRaw]) != "raw-omit" {
			t.Fatal("expected file:// mirror to hold >256 KiB revprop before DAV CopyRevProps")
		}

		// 2) Subsequent DAV -> file:// CopyRevProps MUST return an explicit error rather
		//    than silently omitting overCeilingRaw and deleting it from fileDst!
		overSrcSrv := httptest.NewServer(&dav.Handler{RootPath: overSrcDir, MountPath: "/src", User: func(*http.Request) string { return "syncer" }})
		defer overSrcSrv.Close()
		davOverSrc, _, err := ra.Open(ctx, overSrcSrv.URL+"/src", nil)
		check(t, err)
		defer testutil.Close(t, davOverSrc)

		davToFile := Mirror{Source: davOverSrc, Destination: fileDst}
		if copyErr := davToFile.CopyRevProps(ctx, 2, 2); copyErr == nil {
			t.Fatal("DAV CopyRevProps on >256 KiB valid-XML revprop unexpectedly succeeded")
		}
		rev2After, err := fileDst.RevProps(ctx, 2)
		check(t, err)
		if string(rev2After[overCeilingRaw]) != "raw-omit" {
			t.Fatal("DAV CopyRevProps silently deleted existing >256 KiB revprop on mirror")
		}
	})
}
