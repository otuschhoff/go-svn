package ralocal

import (
	"bytes"
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

type nilCredentialProvider struct{}

func (nilCredentialProvider) Get(context.Context, auth.Kind, string, string) (*auth.Credentials, error) {
	return nil, nil //nolint:nilnil // intentionally returning (nil, nil) to exercise nil-creds guard
}

func (nilCredentialProvider) Save(context.Context, *auth.Credentials) error { return nil }

func TestSessionPathSandboxRejectsParentEscapeAndNUL(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Open(ctx, extractFixture(t, 8))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, repo)

	session, err := NewSession(repo, clientRoot, clientRoot+"/trunk")
	if err != nil {
		t.Fatal(err)
	}
	session.SetUser("alice")

	metaReader, err := session.OpenUpdateMetaReader(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}

	malicious := []string{
		"..",
		"../branches",
		"sub/../../branches",
		"/../branches",
		"README.txt\x00extra",
	}

	exerciseAll := func(t *testing.T, bad string) {
		t.Helper()
		checkSyntax := func(op string, got error) {
			t.Helper()
			if !errors.Is(got, svn.ErrFSPathSyntax) {
				t.Errorf("%s(%q) = %v, want ErrFSPathSyntax", op, bad, got)
			}
		}
		_, err := session.CheckPath(ctx, bad, 4)
		checkSyntax("CheckPath", err)
		_, err = session.Stat(ctx, bad, 4)
		checkSyntax("Stat", err)
		_, _, err = session.GetFile(ctx, bad, 4, &bytes.Buffer{}, true)
		checkSyntax("GetFile", err)
		_, _, _, err = session.GetDir(ctx, bad, 4, svn.DirentAll)
		checkSyntax("GetDir", err)
		checkSyntax("List", session.List(ctx, bad, 4, nil, svn.DepthInfinity, svn.DirentKind, nil))
		checkSyntax("Log", session.Log(ctx, ra.LogOptions{Paths: []string{bad}, Start: 1, End: 4}, nil))
		_, err = session.GetLocations(ctx, bad, 4, []svn.Revnum{1})
		checkSyntax("GetLocations", err)
		checkSyntax("GetLocationSegments", session.GetLocationSegments(ctx, bad, 4, 4, 1, nil))
		checkSyntax("GetFileRevs", session.GetFileRevs(ctx, bad, 1, 4, false, nil))
		_, err = session.GetInheritedProps(ctx, bad, 4)
		checkSyntax("GetInheritedProps", err)
		_, err = session.GetMergeinfo(ctx, []string{bad}, 4, mergeinfo.InheritanceExplicit, false)
		checkSyntax("GetMergeinfo", err)
		_, err = session.GetDeletedRev(ctx, bad, 1, 4)
		checkSyntax("GetDeletedRev", err)
		_, err = session.GetLock(ctx, bad)
		checkSyntax("GetLock", err)
		_, err = session.GetLocks(ctx, bad, svn.DepthInfinity)
		checkSyntax("GetLocks", err)
		_, _, err = session.NodeMetadata(ctx, bad, 4)
		checkSyntax("NodeMetadata", err)
		_, err = session.FileChecksum(ctx, bad, 4, svn.ChecksumSHA1)
		checkSyntax("FileChecksum", err)
		_, err = metaReader.NodeUpdateInfo(ctx, bad, true)
		checkSyntax("NodeUpdateInfo", err)
		_, err = session.DoUpdate(ctx, 4, bad, svn.DepthInfinity, false, false, delta.NewTreeBuilder())
		checkSyntax("DoUpdate", err)
		_, err = session.DoSwitch(ctx, 4, bad, svn.DepthInfinity, clientRoot+"/branches", false, false, delta.NewTreeBuilder())
		checkSyntax("DoSwitch", err)
		_, err = session.DoStatus(ctx, bad, 4, svn.DepthInfinity, delta.NewTreeBuilder())
		checkSyntax("DoStatus", err)
		_, err = session.DoDiff(ctx, 4, bad, svn.DepthInfinity, false, false, clientRoot+"/branches", delta.NewTreeBuilder())
		checkSyntax("DoDiff", err)
		_, err = session.GetCommitEditor(ctx, nil, map[string]string{bad: "opaquelocktoken:x"}, false, nil)
		checkSyntax("GetCommitEditor", err)
		checkSyntax("Lock", session.Lock(ctx, map[string]svn.Revnum{bad: 4}, "", false, nil))
		checkSyntax("Unlock", session.Unlock(ctx, map[string]string{bad: "opaquelocktoken:x"}, false, nil))
	}

	for _, bad := range malicious {
		exerciseAll(t, bad)
	}

	// With Authz enabled, invalid ".." or NUL paths must still fail with
	// ErrFSPathSyntax before consulting Authz with any escaped path.
	session.SetAuthz(func(_ context.Context, p string, _, _ bool) (bool, error) {
		if p != "" && p != "/trunk" && !strings.HasPrefix(p, "/trunk/") {
			t.Errorf("authz consulted outside /trunk sandbox: %q", p)
		}
		return true, nil
	})
	for _, bad := range malicious {
		exerciseAll(t, bad)
	}

	// Non-canonical relative paths that stay within session.base still normalize cleanly.
	for _, rel := range []string{"/README.txt", "./README.txt", "//README.txt/"} {
		kind, err := session.CheckPath(ctx, rel, 4)
		if err != nil || kind != svn.NodeFile {
			t.Fatalf("CheckPath(%q) = %v, %v; want NodeFile", rel, kind, err)
		}
	}
}

func TestOpenFileURLValidationAndRedaction(t *testing.T) {
	ctx := t.Context()
	repoDir := extractFixture(t, 8)
	baseURL := fileURL(repoDir)

	for _, badURL := range []string{
		baseURL + "%00/trunk",
		baseURL + "?",
		baseURL + "?x=1",
		baseURL + "#",
		baseURL + "#frag",
		"file://localhost:8080" + filepath.ToSlash(repoDir),
		"file://remotehost.invalid" + filepath.ToSlash(repoDir),
	} {
		if _, _, err := ra.Open(ctx, badURL, nil); !errors.Is(err, svn.ErrRAIllegalURL) {
			t.Errorf("ra.Open(%q) = %v, want ErrRAIllegalURL", badURL, err)
		}
	}

	repo, err := repos.Open(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, repo)

	if _, badErr := NewSession(repo, "", clientRoot); !errors.Is(badErr, svn.ErrIncorrectParams) {
		t.Fatalf("NewSession empty rootURL = %v, want ErrIncorrectParams", badErr)
	}
	if _, badErr := NewSession(repo, "/", clientRoot); !errors.Is(badErr, svn.ErrIncorrectParams) {
		t.Fatalf("NewSession slash rootURL = %v, want ErrIncorrectParams", badErr)
	}

	session, err := NewSession(repo, clientRoot, clientRoot+"/trunk")
	if err != nil {
		t.Fatal(err)
	}

	const secret = "s3cr3t- local"
	foreignURLs := []string{
		"http://alice:" + secret + "@other.invalid/repo?x=y@z",
		"//alice:" + secret + "@other.invalid/repo",
		"https://alice:pa?ss" + secret + "@other.invalid/repo",
	}

	for _, queryURL := range []string{clientRoot + "/trunk?x=1", clientRoot + "/trunk?", clientRoot + "/trunk#frag"} {
		if err = session.Reparent(ctx, queryURL); !errors.Is(err, svn.ErrRAIllegalURL) {
			t.Errorf("Reparent(%q) = %v, want ErrRAIllegalURL", queryURL, err)
		}
	}

	for _, foreignURL := range foreignURLs {
		for name, opErr := range map[string]error{
			"NewSession": func() error {
				_, e := NewSession(repo, clientRoot, foreignURL)
				return e
			}(),
			"Reparent": session.Reparent(ctx, foreignURL),
			"DoSwitch": func() error {
				_, e := session.DoSwitch(ctx, 4, "", svn.DepthEmpty, foreignURL, false, false, delta.NewTreeBuilder())
				return e
			}(),
			"DoDiff": func() error {
				_, e := session.DoDiff(ctx, 4, "", svn.DepthEmpty, false, false, foreignURL, delta.NewTreeBuilder())
				return e
			}(),
			"LinkPath": func() error {
				rep, e := session.DoUpdate(ctx, 4, "", svn.DepthEmpty, false, false, delta.NewTreeBuilder())
				if e != nil {
					return e
				}
				defer func() { _ = rep.AbortReport(ctx) }()
				return rep.LinkPath(ctx, "README.txt", foreignURL, 4, svn.DepthEmpty, false, "")
			}(),
		} {
			if !errors.Is(opErr, svn.ErrRAIllegalURL) {
				t.Errorf("%s(%q) error = %v, want ErrRAIllegalURL", name, foreignURL, opErr)
			}
			if opErr != nil && strings.Contains(opErr.Error(), secret) {
				t.Errorf("%s(%q) error leaked secret: %v", name, foreignURL, opErr)
			}
		}
	}
}

func TestLockAndCommitValidatePathsBeforeAuthz(t *testing.T) {
	ctx := t.Context()
	s := readFixture(t)
	s.SetUser("")
	authzCalls := 0
	s.SetAuthz(func(context.Context, string, bool, bool) (bool, error) {
		authzCalls++
		return false, nil
	})

	if err := s.Lock(ctx, map[string]svn.Revnum{"a": 2, "../outside": 2}, "", true, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("Lock with ../outside under denying authz = %v, want ErrFSPathSyntax", err)
	}
	if err := s.Unlock(ctx, map[string]string{"a": "tok", "../outside": "tok"}, false, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("Unlock with ../outside under denying authz = %v, want ErrFSPathSyntax", err)
	}
	if _, err := s.GetCommitEditor(ctx, nil, map[string]string{"a": "tok", "../outside": "tok"}, false, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("GetCommitEditor with ../outside under denying authz = %v, want ErrFSPathSyntax", err)
	}
	if authzCalls != 0 {
		t.Fatalf("authz called %d times before path validation rejected invalid targets", authzCalls)
	}
}

func TestNilReceiversNilContextsAndNilCredentials(t *testing.T) {
	ctx := t.Context()
	var nilSession *Session
	emptySession := &Session{}

	if nilSession.URL() != "" {
		t.Fatalf("nil URL = %q", nilSession.URL())
	}
	if err := nilSession.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	if err := emptySession.Close(); err != nil {
		t.Fatalf("empty Close = %v", err)
	}

	for _, s := range []*Session{nilSession, emptySession} {
		if err := s.Reparent(ctx, clientRoot); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Reparent = %v", err)
		}
		if _, err := s.RepositoryRoot(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("RepositoryRoot = %v", err)
		}
		if _, err := s.UUID(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("UUID = %v", err)
		}
		if _, err := s.LatestRevision(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("LatestRevision = %v", err)
		}
		if _, err := s.DatedRevision(ctx, time.Now()); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("DatedRevision = %v", err)
		}
		if _, err := s.RevProps(ctx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("RevProps = %v", err)
		}
		if _, _, err := s.RevProp(ctx, 0, "svn:log"); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("RevProp = %v", err)
		}
		if err := s.ChangeRevProp(ctx, 0, "svn:log", []byte("x"), nil, true); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("ChangeRevProp = %v", err)
		}
		if _, err := s.CheckPath(ctx, "", 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("CheckPath = %v", err)
		}
		if _, err := s.Stat(ctx, "", 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Stat = %v", err)
		}
		if _, _, err := s.GetFile(ctx, "", 0, nil, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetFile = %v", err)
		}
		if _, _, _, err := s.GetDir(ctx, "", 0, 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetDir = %v", err)
		}
		if err := s.List(ctx, "", 0, nil, svn.DepthEmpty, 0, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("List = %v", err)
		}
		if err := s.Log(ctx, ra.LogOptions{}, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Log = %v", err)
		}
		if _, err := s.GetLocations(ctx, "", 0, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetLocations = %v", err)
		}
		if err := s.GetLocationSegments(ctx, "", 0, 0, 0, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetLocationSegments = %v", err)
		}
		if err := s.GetFileRevs(ctx, "", 0, 0, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetFileRevs = %v", err)
		}
		if _, err := s.GetInheritedProps(ctx, "", 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetInheritedProps = %v", err)
		}
		if _, err := s.GetMergeinfo(ctx, nil, 0, mergeinfo.InheritanceExplicit, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetMergeinfo = %v", err)
		}
		if _, err := s.GetDeletedRev(ctx, "", 0, 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetDeletedRev = %v", err)
		}
		if _, err := s.GetLock(ctx, ""); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetLock = %v", err)
		}
		if _, err := s.GetLocks(ctx, "", svn.DepthEmpty); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetLocks = %v", err)
		}
		if _, err := s.OpenUpdateMetaReader(ctx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("OpenUpdateMetaReader = %v", err)
		}
		if _, _, err := s.NodeMetadata(ctx, "", 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("NodeMetadata = %v", err)
		}
		if _, err := s.FileChecksum(ctx, "", 0, svn.ChecksumSHA1); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("FileChecksum = %v", err)
		}
		if _, err := s.DoUpdate(ctx, 0, "", svn.DepthEmpty, false, false, delta.NewTreeBuilder()); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("DoUpdate = %v", err)
		}
		if _, err := s.DoSwitch(ctx, 0, "", svn.DepthEmpty, clientRoot, false, false, delta.NewTreeBuilder()); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("DoSwitch = %v", err)
		}
		if _, err := s.DoStatus(ctx, "", 0, svn.DepthEmpty, delta.NewTreeBuilder()); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("DoStatus = %v", err)
		}
		if _, err := s.DoDiff(ctx, 0, "", svn.DepthEmpty, false, false, clientRoot, delta.NewTreeBuilder()); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("DoDiff = %v", err)
		}
		if _, err := s.GetCommitEditor(ctx, nil, nil, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetCommitEditor = %v", err)
		}
		if err := s.Lock(ctx, nil, "", false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Lock = %v", err)
		}
		if err := s.Unlock(ctx, nil, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Unlock = %v", err)
		}
		if err := s.Replay(ctx, 0, 0, false, delta.NewTreeBuilder()); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Replay = %v", err)
		}
		if err := s.ReplayRange(ctx, 0, 0, 0, false, nil, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("ReplayRange = %v", err)
		}
	}

	if _, err := nilSession.HasCapability(ctx, ra.CapabilityDepth); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil HasCapability = %v", err)
	}

	var nilMeta *UpdateMetaReader
	if _, err := nilMeta.NodeUpdateInfo(ctx, "", false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil NodeUpdateInfo = %v", err)
	}
	if _, err := (&UpdateMetaReader{}).NodeUpdateInfo(ctx, "", false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("empty NodeUpdateInfo = %v", err)
	}
	var nilRep *report
	if err := nilRep.LinkPath(ctx, "a", clientRoot, 0, svn.DepthEmpty, false, ""); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil report LinkPath = %v", err)
	}

	// Valid session with nil context and nil-returning auth provider must never panic.
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, repo)

	opened, _, err := ra.Open(ctx, fileURL(repoDir), &ra.Callbacks{
		Auth: auth.Baton{Providers: []auth.Provider{nilCredentialProvider{}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, opened)

	if _, ctxErr := opened.LatestRevision(nil); !errors.Is(ctxErr, svn.ErrIncorrectParams) { //nolint:staticcheck // intentionally testing nil context guard
		t.Fatalf("LatestRevision(nil) = %v, want ErrIncorrectParams", ctxErr)
	}
	if _, ctxErr := opened.HasCapability(nil, ra.CapabilityDepth); !errors.Is(ctxErr, svn.ErrIncorrectParams) { //nolint:staticcheck // intentionally testing nil context guard
		t.Fatalf("HasCapability(nil) = %v, want ErrIncorrectParams", ctxErr)
	}
	editor, err := opened.GetCommitEditor(ctx, svn.Props{"svn:log": []byte("msg")}, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = editor.AbortEdit(ctx)
}

func TestReplayRangeMaxInt64ReturnsNoSuchRevision(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Open(ctx, extractFixture(t, 8))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, repo)

	session, err := NewSession(repo, clientRoot, clientRoot)
	if err != nil {
		t.Fatal(err)
	}

	const maxRev = svn.Revnum(math.MaxInt64)
	err = session.ReplayRange(ctx, maxRev, maxRev, 0, true,
		func(svn.Revnum, svn.Props) (delta.Editor, error) {
			return delta.NewTreeBuilder(), nil
		},
		func(svn.Revnum, svn.Props, delta.Editor) error {
			return nil
		},
	)
	if !errors.Is(err, svn.ErrFSNoSuchRevision) {
		t.Fatalf("ReplayRange(MaxInt64, MaxInt64) = %v, want ErrFSNoSuchRevision", err)
	}
}

func TestCanceledContextPropagatesPromptly(t *testing.T) {
	live := t.Context()
	repo, err := repos.Open(live, extractFixture(t, 8))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, repo)

	session, err := NewSession(repo, clientRoot, clientRoot)
	if err != nil {
		t.Fatal(err)
	}

	canceled, cancel := context.WithCancel(live)
	cancel()

	if err := session.Reparent(canceled, clientRoot); !errors.Is(err, context.Canceled) {
		t.Errorf("Reparent canceled = %v", err)
	}
	if _, err := session.RepositoryRoot(canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("RepositoryRoot canceled = %v", err)
	}
	if _, err := session.HasCapability(canceled, ra.CapabilityDepth); !errors.Is(err, context.Canceled) {
		t.Errorf("HasCapability canceled = %v", err)
	}
	if _, _, _, err := session.GetDir(canceled, "trunk", 4, svn.DirentAll); !errors.Is(err, context.Canceled) {
		t.Errorf("GetDir canceled = %v", err)
	}
	if err := session.List(canceled, "trunk", 4, nil, svn.DepthInfinity, svn.DirentAll, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("List canceled = %v", err)
	}
	if _, err := session.GetInheritedProps(canceled, "trunk/README.txt", 4); !errors.Is(err, context.Canceled) {
		t.Errorf("GetInheritedProps canceled = %v", err)
	}
	if _, err := session.GetMergeinfo(canceled, []string{"trunk"}, 4, mergeinfo.InheritanceExplicit, false); !errors.Is(err, context.Canceled) {
		t.Errorf("GetMergeinfo canceled = %v", err)
	}
	if _, err := session.GetLocks(canceled, "", svn.DepthInfinity); !errors.Is(err, context.Canceled) {
		t.Errorf("GetLocks canceled = %v", err)
	}
}

func TestConcurrentSessionReadsAndEntryRevPropInvalidation(t *testing.T) {
	ctx := t.Context()
	repoDir := extractFixture(t, 8)
	rawSession, _, err := ra.Open(ctx, fileURL(repoDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, rawSession)

	session, ok := rawSession.(*Session)
	if !ok {
		t.Fatalf("unexpected session type %T", rawSession)
	}
	// Allow revprop changes without a pre-revprop-change hook in this unit test.
	session.repository = session.repository.WithRevpropHooks(false, false)

	const workers = 16
	const iters = 15
	var wg sync.WaitGroup
	wg.Add(workers)
	for worker := range workers {
		go func() {
			defer wg.Done()
			var buf bytes.Buffer
			for iter := range iters {
				buf.Reset()
				if _, props, err := session.GetFile(ctx, "trunk/README.txt", 4, &buf, true); err != nil || len(props[svn.EntryUUID]) == 0 {
					t.Errorf("GetFile: err=%v props=%v", err, props)
					return
				}
				if _, _, _, err := session.GetDir(ctx, "trunk", 4, svn.DirentAll); err != nil {
					t.Errorf("GetDir: %v", err)
					return
				}
				if _, _, err := session.NodeMetadata(ctx, "trunk/README.txt", 4); err != nil {
					t.Errorf("NodeMetadata: %v", err)
					return
				}
				meta, err := session.OpenUpdateMetaReader(ctx, 4)
				if err != nil {
					t.Errorf("OpenUpdateMetaReader: %v", err)
					return
				}
				if _, err := meta.NodeUpdateInfo(ctx, "trunk/README.txt", true); err != nil {
					t.Errorf("NodeUpdateInfo: %v", err)
					return
				}
				if worker == 0 && iter%5 == 0 {
					if err := session.ChangeRevProp(ctx, 4, "svn:author", []byte("concurrent-author"), nil, true); err != nil {
						t.Errorf("ChangeRevProp: %v", err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}
