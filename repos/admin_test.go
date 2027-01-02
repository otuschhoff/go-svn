package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

type stubMinimalFS struct {
	verifyCalled bool
}

func (s *stubMinimalFS) Path() string { return "" }
func (s *stubMinimalFS) UUID(context.Context) (string, error) {
	return "00000000-0000-0000-0000-000000000000", nil
}
func (s *stubMinimalFS) YoungestRevision(context.Context) (svn.Revnum, error) { return 0, nil }
func (s *stubMinimalFS) BeginTxn(context.Context, svn.Revnum) (fs.Txn, error) {
	return nil, svn.ErrFSUnsupportedFormat
}

func (s *stubMinimalFS) RevisionProps(context.Context, svn.Revnum) (svn.Props, error) {
	return svn.Props{}, nil
}

func (s *stubMinimalFS) ChangeRevisionProp(context.Context, svn.Revnum, string, []byte, []byte, bool) error {
	return svn.ErrFSUnsupportedFormat
}

func (s *stubMinimalFS) RevisionRoot(context.Context, svn.Revnum) (fs.Root, error) {
	return nil, svn.ErrFSUnsupportedFormat
}

func (s *stubMinimalFS) Lock(context.Context, string, string, string, string, time.Time, bool) (*svn.Lock, error) {
	return nil, svn.ErrFSUnsupportedFormat
}

func (s *stubMinimalFS) Unlock(context.Context, string, string, bool) error {
	return svn.ErrFSNoSuchLock
}
func (s *stubMinimalFS) GetLock(context.Context, string) (*svn.Lock, error) { return nil, nil }
func (s *stubMinimalFS) GetLocks(context.Context, string, svn.Depth) (map[string]*svn.Lock, error) {
	return nil, nil
}

type stubVerifierOnlyFS struct {
	stubMinimalFS
}

func (s *stubVerifierOnlyFS) Verify(_ context.Context, _, _ svn.Revnum) error {
	s.verifyCalled = true
	return nil
}

type adminTypedNilCtx struct{}

func (c *adminTypedNilCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *adminTypedNilCtx) Done() <-chan struct{}       { return nil }
func (c *adminTypedNilCtx) Err() error                  { return nil }
func (c *adminTypedNilCtx) Value(any) any               { return nil }

func ensureParentDirInTxn(ctx context.Context, t *testing.T, root fs.TxnRoot, relPath string) {
	t.Helper()
	dir := filepath.ToSlash(filepath.Dir(relPath))
	if dir == "." || dir == "/" {
		return
	}
	kind, err := root.CheckPath(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if kind == svn.NodeNone {
		if err = root.MakeDir(ctx, dir); err != nil {
			t.Fatal(err)
		}
	}
}

func commitSimpleFile(t *testing.T, repo *Repository, relPath, content, logMsg string) svn.Revnum {
	t.Helper()
	ctx := t.Context()
	youngest, err := repo.Youngest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txn, err := repo.fs.BeginTxn(ctx, youngest)
	if err != nil {
		t.Fatal(err)
	}
	if logMsg != "" {
		if err = txn.ChangeProperty(ctx, svnprops.Log, []byte(logMsg)); err != nil {
			t.Fatal(err)
		}
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ensureParentDirInTxn(ctx, t, root, relPath)
	kind, err := root.CheckPath(ctx, relPath)
	if err != nil {
		t.Fatal(err)
	}
	if kind == svn.NodeNone {
		if err = root.MakeFile(ctx, relPath); err != nil {
			t.Fatal(err)
		}
	}
	if err = root.ApplyText(ctx, relPath, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	rev, err := txn.Commit(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func TestAdminNilReceiverCanceledCtxAndUnsupportedBackend(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, badRepo := range []*Repository{nil, {}} {
		if err := badRepo.Pack(ctx, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Pack(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
		if err := badRepo.Verify(ctx, 0, 0, VerifyOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Verify(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
		if _, err := badRepo.ListTransactions(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("ListTransactions(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
		if err := badRepo.PurgeTransactions(ctx, []string{"0-1"}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("PurgeTransactions(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
		if err := badRepo.ChangeTxnProp(ctx, "0-1", svnprops.Log, []byte("x")); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("ChangeTxnProp(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
		if _, err := badRepo.RemoveLocks(ctx, []string{"/a"}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("RemoveLocks(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
		if err := badRepo.SetUUID(ctx, ""); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("SetUUID(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
		if _, err := badRepo.Info(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Info(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
		if err := badRepo.Hotcopy(ctx, filepath.Join(t.TempDir(), "dst"), HotcopyOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Hotcopy(%v) = %v, want ErrIncorrectParams", badRepo, err)
		}
	}

	minimal := &Repository{fs: &stubMinimalFS{}}
	if err := minimal.Pack(ctx, nil); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("minimal Pack = %v, want ErrFSUnsupportedFormat", err)
	}
	if err := minimal.Verify(ctx, 0, 0, VerifyOptions{}); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("minimal Verify = %v, want ErrFSUnsupportedFormat", err)
	}
	if _, err := minimal.ListTransactions(ctx); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("minimal ListTransactions = %v, want ErrFSUnsupportedFormat", err)
	}
	if err := minimal.PurgeTransactions(ctx, []string{"0-1"}); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("minimal PurgeTransactions = %v, want ErrFSUnsupportedFormat", err)
	}
	if err := minimal.SetUUID(ctx, ""); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("minimal SetUUID = %v, want ErrFSUnsupportedFormat", err)
	}
	if err := minimal.Hotcopy(ctx, filepath.Join(t.TempDir(), "dst"), HotcopyOptions{}); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("minimal Hotcopy = %v, want ErrFSUnsupportedFormat", err)
	}
	// Fallback single-target RemoveLocks path on non-BatchLocker backend.
	removed, err := minimal.RemoveLocks(ctx, []string{"/a", "/b"})
	if err != nil || !slices.Equal(removed, []bool{false, false}) {
		t.Fatalf("minimal RemoveLocks = (%v, %v), want ([false false], nil)", removed, err)
	}

	vOnly := &stubVerifierOnlyFS{}
	vRepo := &Repository{fs: vOnly}
	var fallbackNotified []svn.Revnum
	if err = vRepo.Verify(ctx, 0, 0, VerifyOptions{
		MetadataOnly: true,
		Notify: func(r svn.Revnum) error {
			fallbackNotified = append(fallbackNotified, r)
			return nil
		},
	}); err != nil || !vOnly.verifyCalled || !slices.Equal(fallbackNotified, []svn.Revnum{0}) {
		t.Fatalf("Verifier-only MetadataOnly Verify = %v (called=%v notified=%v)", err, vOnly.verifyCalled, fallbackNotified)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = minimal.Pack(canceled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Pack = %v, want context.Canceled", err)
	}
	if err = Hotcopy(canceled, "src", "dst", HotcopyOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Hotcopy = %v, want context.Canceled", err)
	}

	var typedNil *adminTypedNilCtx
	var nilCtx context.Context = typedNil
	info, err := minimal.Info(nilCtx)
	if err != nil || info.CompatibleVersion != "1.0.0" {
		t.Fatalf("typed-nil ctx Info = (%+v, %v)", info, err)
	}
}

func TestPackAndInfoAcrossFormats(t *testing.T) {
	t.Parallel()
	svnadminPath, svnadminErr := exec.LookPath("svnadmin")

	cases := []struct {
		format     int
		shardSize  int64
		wantCompat string
		wantShard  bool
		wantLogic  bool
		wantPackOK bool
	}{
		{format: 2, shardSize: 0, wantCompat: "1.4.0", wantShard: false, wantLogic: false, wantPackOK: false},
		{format: 4, shardSize: 2, wantCompat: "1.6.0", wantShard: true, wantLogic: false, wantPackOK: true},
		{format: 6, shardSize: 2, wantCompat: "1.8.0", wantShard: true, wantLogic: false, wantPackOK: true},
		{format: 7, shardSize: 2, wantCompat: "1.9.0", wantShard: true, wantLogic: true, wantPackOK: true},
		{format: 8, shardSize: 2, wantCompat: "1.10.0", wantShard: true, wantLogic: true, wantPackOK: true},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("format_%d", tc.format), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			repoDir := filepath.Join(t.TempDir(), "repo")
			repo, err := Create(ctx, repoDir, CreateOptions{Format: tc.format, ShardSize: tc.shardSize})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })

			for i := 1; i <= 4; i++ {
				commitSimpleFile(t, repo, fmt.Sprintf("/f%d.txt", i), fmt.Sprintf("payload-%d\n", i), fmt.Sprintf("r%d", i))
			}

			beforeInfo, err := repo.Info(ctx)
			if err != nil {
				t.Fatalf("Info before Pack: %v", err)
			}
			if beforeInfo.CompatibleVersion != tc.wantCompat || beforeInfo.Sharded != tc.wantShard || beforeInfo.LogicalAddressing != tc.wantLogic {
				t.Fatalf("Info mismatch: got %+v", beforeInfo)
			}
			if tc.format >= 3 && !slices.Equal(beforeInfo.Capabilities, []string{"mergeinfo"}) {
				t.Fatalf("Capabilities = %v, want [mergeinfo]", beforeInfo.Capabilities)
			}
			if tc.format < 3 && len(beforeInfo.Capabilities) != 0 {
				t.Fatalf("Capabilities = %v, want empty", beforeInfo.Capabilities)
			}

			var actions []fs.PackAction
			packErr := repo.Pack(ctx, func(_ int64, action fs.PackAction) error {
				actions = append(actions, action)
				return nil
			})
			if !tc.wantPackOK {
				if !errors.Is(packErr, svn.ErrFSUnsupportedFormat) {
					t.Fatalf("Pack on format %d = %v, want ErrFSUnsupportedFormat", tc.format, packErr)
				}
				return
			}
			if packErr != nil {
				t.Fatalf("Pack on format %d: %v", tc.format, packErr)
			}
			if len(actions) == 0 {
				t.Fatal("expected Pack notifications")
			}

			afterInfo, err := repo.Info(ctx)
			if err != nil {
				t.Fatalf("Info after Pack: %v", err)
			}
			// 5 revisions total (r0..r4) with shard size 2 -> 2 completed shards (0..1 and 2..3).
			if afterInfo.ShardsPacked != 2 || afterInfo.ShardsTotal != 2 {
				t.Fatalf("ShardsPacked/ShardsTotal = %d/%d, want 2/2", afterInfo.ShardsPacked, afterInfo.ShardsTotal)
			}
			if err = repo.Verify(ctx, svn.InvalidRevnum, svn.InvalidRevnum, VerifyOptions{}); err != nil {
				t.Fatalf("Verify after Pack: %v", err)
			}
			if svnadminErr == nil {
				cmd, cErr := testutil.SVNCommand(ctx, svnadminPath, "verify", repoDir)
				if cErr != nil {
					t.Fatal(cErr)
				}
				if out, vErr := cmd.CombinedOutput(); vErr != nil {
					t.Fatalf("svnadmin verify format %d: %v\n%s", tc.format, vErr, out)
				}
			}
		})
	}
}

func TestVerifyRangesMetadataOnlyAndCorruptionDetection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := Create(ctx, repoDir, CreateOptions{Format: 6, ShardSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	commitSimpleFile(t, repo, "/alpha.txt", "alpha-content-12345\n", "r1")
	commitSimpleFile(t, repo, "/beta.txt", "beta-content-67890\n", "r2")

	var verified []svn.Revnum
	if err = repo.Verify(ctx, svn.InvalidRevnum, svn.InvalidRevnum, VerifyOptions{
		Notify: func(r svn.Revnum) error {
			verified = append(verified, r)
			return nil
		},
	}); err != nil {
		t.Fatalf("Verify full: %v", err)
	}
	if !slices.Equal(verified, []svn.Revnum{0, 1, 2}) {
		t.Fatalf("verified revisions = %v, want [0 1 2]", verified)
	}

	// Range validation.
	if err = repo.Verify(ctx, 2, 1, VerifyOptions{}); !errors.Is(err, svn.ErrReposBadArgs) {
		t.Fatalf("Verify(2, 1) = %v, want ErrReposBadArgs", err)
	}
	if err = repo.Verify(ctx, -2, 1, VerifyOptions{}); !errors.Is(err, svn.ErrReposBadArgs) {
		t.Fatalf("Verify(-2, 1) = %v, want ErrReposBadArgs", err)
	}
	if err = repo.Verify(ctx, 0, 99, VerifyOptions{}); !errors.Is(err, svn.ErrFSNoSuchRevision) {
		t.Fatalf("Verify(0, 99) = %v, want ErrFSNoSuchRevision", err)
	}
	if err = repo.Verify(ctx, 99, 99, VerifyOptions{}); !errors.Is(err, svn.ErrFSNoSuchRevision) {
		t.Fatalf("Verify(99, 99) = %v, want ErrFSNoSuchRevision", err)
	}

	// Notify abort propagates caller error directly.
	stopErr := errors.New("stop verify")
	if err = repo.Verify(ctx, 0, 2, VerifyOptions{
		Notify: func(r svn.Revnum) error {
			if r == 1 {
				return stopErr
			}
			return nil
		},
	}); !errors.Is(err, stopErr) {
		t.Fatalf("Verify notify abort = %v, want stopErr", err)
	}

	// Corrupt payload byte in r2 revision file: r0..r1 verify still passes,
	// MetadataOnly on r2 passes (trailer intact), full Verify on r2 fails!
	repoOSRoot, err := os.OpenRoot(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repoOSRoot.Close() }()
	rev2Rel := filepath.Join("db", "revs", "0", "2")
	if err = repoOSRoot.Chmod(rev2Rel, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := repoOSRoot.ReadFile(rev2Rel)
	if err != nil {
		t.Fatal(err)
	}
	idx := bytes.Index(raw, []byte("beta-content"))
	if idx < 0 {
		// Zlib-compressed or delta body: flip first byte after "DELTA\n" or "PLAIN\n".
		idx = 6
	}
	raw[idx] ^= 0xff
	if err = repoOSRoot.WriteFile(rev2Rel, raw, 0o444); err != nil {
		t.Fatal(err)
	}

	if err = repo.Verify(ctx, 0, 1, VerifyOptions{SkipRepCache: true}); err != nil {
		t.Fatalf("Verify(0, 1) unaffected range: %v", err)
	}
	if err = repo.Verify(ctx, 2, 2, VerifyOptions{MetadataOnly: true}); err != nil {
		t.Fatalf("Verify(2, 2, MetadataOnly) = %v, want nil", err)
	}
	if err = repo.Verify(ctx, 2, 2, VerifyOptions{SkipRepCache: true}); err == nil {
		t.Fatal("Verify(2, 2) expected checksum/decompression failure on corrupted r2")
	}
}

func TestTransactionsListPurgeAndChangeTxnProp(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := Create(ctx, repoDir, CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	t1, err := repo.fs.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := repo.fs.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Also simulate an incomplete/crashed transaction directory.
	crashedTxn := "0-z"
	if err = os.MkdirAll(filepath.Join(repoDir, "db", "transactions", crashedTxn+".txn"), 0o755); err != nil {
		t.Fatal(err)
	}

	txns, err := repo.ListTransactions(ctx)
	if err != nil {
		t.Fatalf("ListTransactions: %v", err)
	}
	want := []string{t1.Name(), t2.Name(), crashedTxn}
	slices.Sort(want)
	if !slices.Equal(txns, want) {
		t.Fatalf("ListTransactions = %v, want %v", txns, want)
	}

	// ChangeTxnProp validation and round-trip.
	if err = repo.ChangeTxnProp(ctx, t1.Name(), svnprops.Log, []byte("staged log")); err != nil {
		t.Fatalf("ChangeTxnProp set: %v", err)
	}
	if err = repo.ChangeTxnProp(ctx, t1.Name(), svnprops.Log, []byte("bad\r\nlog")); !errors.Is(err, svn.ErrBadPropertyValue) {
		t.Fatalf("ChangeTxnProp CRLF svn:log = %v, want ErrBadPropertyValue", err)
	}
	if err = repo.ChangeTxnProp(ctx, t1.Name(), "svn:wc:ra_dav:version-url", []byte("x")); !errors.Is(err, svn.ErrReposBadArgs) {
		t.Fatalf("ChangeTxnProp non-regular svn:wc:* = %v, want ErrReposBadArgs", err)
	}
	if err = repo.ChangeTxnProp(ctx, t1.Name(), "", []byte("x")); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeTxnProp empty name = %v, want ErrIncorrectParams", err)
	}
	props, err := t1.Properties(ctx)
	if err != nil || string(props[svnprops.Log]) != "staged log" {
		t.Fatalf("txn props = %v, err = %v", props, err)
	}
	if err = repo.ChangeTxnProp(ctx, t1.Name(), svnprops.Log, nil); err != nil {
		t.Fatalf("ChangeTxnProp delete: %v", err)
	}
	props, err = t1.Properties(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := props[svnprops.Log]; ok {
		t.Fatal("expected svn:log to be deleted from transaction")
	}

	if err = repo.PurgeTransactions(ctx, want); err != nil {
		t.Fatalf("PurgeTransactions: %v", err)
	}
	remaining, err := repo.ListTransactions(ctx)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("remaining transactions = %v, err = %v", remaining, err)
	}
}

func TestRemoveLocksAndSetUUID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	commitSimpleFile(t, repo, "/a.txt", "a\n", "r1")
	commitSimpleFile(t, repo, "/sub/b.txt", "b\n", "r2")

	userView := repo.WithUser("alice").WithHookRunner(func(_ context.Context, name string, _ []string, _ []byte) (string, error) {
		if name == "pre-unlock" {
			return "", svn.NewError(svn.ErrReposHookFailure, "unlock vetoed")
		}
		return "", nil
	})
	if _, err = userView.Lock(ctx, "/a.txt", "", "alice", "lock a", time.Time{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err = userView.Lock(ctx, "/sub/b.txt", "", "alice", "lock b", time.Time{}, false); err != nil {
		t.Fatal(err)
	}

	// Normal Unlock is vetoed by pre-unlock, while admin RemoveLocks bypasses hooks and owner checks.
	if err = userView.Unlock(ctx, "/a.txt", "", true); !errors.Is(err, svn.ErrReposHookFailure) {
		t.Fatalf("Unlock under veto hook = %v, want ErrReposHookFailure", err)
	}
	removed, err := userView.RemoveLocks(ctx, []string{"/nonexistent.txt", "a.txt", "/sub/b.txt"})
	if err != nil {
		t.Fatalf("RemoveLocks: %v", err)
	}
	if !slices.Equal(removed, []bool{false, true, true}) {
		t.Fatalf("RemoveLocks = %v, want [false true true]", removed)
	}
	if _, err = userView.RemoveLocks(ctx, []string{"../escape"}); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("RemoveLocks('../escape') = %v, want ErrFSPathSyntax", err)
	}
	if _, err = userView.RemoveLocks(ctx, []string{"/"}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("RemoveLocks('/') = %v, want ErrIncorrectParams", err)
	}

	origInst := repo.InstanceID()
	if origInst == "" {
		t.Fatal("expected non-empty format 8 InstanceID")
	}
	const upperUUID = "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
	if err = repo.SetUUID(ctx, upperUUID); err != nil {
		t.Fatalf("SetUUID(explicit): %v", err)
	}
	gotUUID, err := repo.UUID(ctx)
	if err != nil || gotUUID != upperUUID {
		t.Fatalf("UUID = (%q, %v), want %q", gotUUID, err, upperUUID)
	}
	if repo.InstanceID() != origInst {
		t.Fatalf("InstanceID changed from %q to %q", origInst, repo.InstanceID())
	}

	// Empty string generates a fresh RFC 4122 v4 UUID.
	if err = repo.SetUUID(ctx, ""); err != nil {
		t.Fatalf("SetUUID(auto): %v", err)
	}
	autoUUID, err := repo.UUID(ctx)
	if err != nil || autoUUID == upperUUID || !isValidCanonicalUUID(autoUUID) {
		t.Fatalf("auto UUID = (%q, %v)", autoUUID, err)
	}

	for _, bad := range []string{"not-a-uuid", "11111111_2222_3333_4444_555555555555", "11111111-2222-3333-4444-55555555555g"} {
		if err = repo.SetUUID(ctx, bad); !errors.Is(err, svn.ErrBadUUID) {
			t.Fatalf("SetUUID(%q) = %v, want ErrBadUUID", bad, err)
		}
	}
}

func TestHotcopyWrapperHooksConfAndSymlinkConfinement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srcDir := filepath.Join(t.TempDir(), "src")
	repo, err := Create(ctx, srcDir, CreateOptions{Format: 8, ShardSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	hookScript := "#!/bin/sh\n# custom pre-commit\nexit 0\n"
	hookPath := filepath.Join(srcDir, "hooks", "pre-commit")
	if err = os.WriteFile(hookPath, []byte(hookScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(srcDir, "conf", "extra"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(filepath.Join(srcDir, "conf", "extra"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(srcDir, "conf", "extra", "custom.conf"), []byte("k = v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(filepath.Join(srcDir, "conf", "passwd"), 0o400); err != nil {
		t.Fatal(err)
	}
	commitSimpleFile(t, repo, "/doc.txt", "v1\n", "r1")
	commitSimpleFile(t, repo, "/doc.txt", "v2\n", "r2")
	if err = repo.Pack(ctx, nil); err != nil {
		t.Fatal(err)
	}

	dstDir := filepath.Join(t.TempDir(), "backup")
	// Reject destinations nested inside the source repository before creating anything.
	nestedDst := filepath.Join(srcDir, "conf", "nested-backup")
	if err = repo.Hotcopy(ctx, nestedDst, HotcopyOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Hotcopy into nested source path = %v, want ErrIncorrectParams", err)
	}
	if _, statErr := os.Lstat(nestedDst); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("nested Hotcopy created %s", nestedDst)
	}

	if err = Hotcopy(ctx, srcDir, dstDir, HotcopyOptions{}); err != nil {
		t.Fatalf("fresh Hotcopy: %v", err)
	}

	dstOSRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstOSRoot.Close() }()

	copiedHook, err := dstOSRoot.ReadFile(filepath.Join("hooks", "pre-commit"))
	if err != nil || string(copiedHook) != hookScript {
		t.Fatalf("copied hook = (%q, %v)", copiedHook, err)
	}
	if runtime.GOOS != "windows" {
		st, sErr := dstOSRoot.Stat(filepath.Join("hooks", "pre-commit"))
		if sErr != nil || st.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected executable hook in hotcopy, got mode=%v err=%v", st.Mode(), sErr)
		}
		pwSt, pErr := dstOSRoot.Stat(filepath.Join("conf", "passwd"))
		if pErr != nil || pwSt.Mode().Perm() != 0o400 {
			t.Fatalf("expected 0400 conf/passwd in hotcopy, got mode=%o err=%v", pwSt.Mode().Perm(), pErr)
		}
		dirSt, dErr := dstOSRoot.Stat(filepath.Join("conf", "extra"))
		if dErr != nil || dirSt.Mode().Perm() != 0o700 {
			t.Fatalf("expected 0700 conf/extra in hotcopy, got mode=%o err=%v", dirSt.Mode().Perm(), dErr)
		}
	}
	copiedExtra, err := dstOSRoot.ReadFile(filepath.Join("conf", "extra", "custom.conf"))
	if err != nil || string(copiedExtra) != "k = v1\n" {
		t.Fatalf("copied nested conf = (%q, %v)", copiedExtra, err)
	}
	for _, lockName := range []string{"db.lock", "db-logs.lock"} {
		if _, sErr := dstOSRoot.Stat(filepath.Join("locks", lockName)); sErr != nil {
			t.Fatalf("missing hotcopy locks/%s: %v", lockName, sErr)
		}
	}

	// Local file in destination hooks must survive incremental hotcopy while source changes sync over.
	localMarker := filepath.Join(dstDir, "hooks", "local-only.txt")
	if err = os.WriteFile(localMarker, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(srcDir, "conf", "extra", "custom.conf"), []byte("k = v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commitSimpleFile(t, repo, "/doc.txt", "v3\n", "r3")

	if err = repo.Hotcopy(ctx, dstDir, HotcopyOptions{Incremental: true}); err != nil {
		t.Fatalf("incremental Hotcopy: %v", err)
	}
	updatedExtra, err := dstOSRoot.ReadFile(filepath.Join("conf", "extra", "custom.conf"))
	if err != nil || string(updatedExtra) != "k = v2\n" {
		t.Fatalf("incremental conf = (%q, %v)", updatedExtra, err)
	}
	if _, err = os.Stat(localMarker); err != nil {
		t.Fatalf("incremental Hotcopy removed destination local file: %v", err)
	}

	dstRepo, err := Open(ctx, dstDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dstRepo.Close() })
	if y, yErr := dstRepo.Youngest(ctx); yErr != nil || y != 3 {
		t.Fatalf("dst youngest = (%d, %v), want (3, nil)", y, yErr)
	}
	if err = dstRepo.Verify(ctx, 0, 3, VerifyOptions{}); err != nil {
		t.Fatalf("dst Verify: %v", err)
	}

	assertHotcopySymlinkRejectedOnUnix(t, repo, srcDir, dstDir)
}

func assertHotcopySymlinkRejectedOnUnix(t *testing.T, repo *Repository, srcDir, dstDir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	ctx := t.Context()
	outsideSecret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	evilLink := filepath.Join(srcDir, "hooks", "evil-link")
	if err := os.Symlink(outsideSecret, evilLink); err != nil {
		return
	}
	// 1. Fresh hotcopy with read-only 0500 conf/extra + hook symlink must reject symlink and remove destination cleanly.
	if err := os.Chmod(filepath.Join(srcDir, "conf", "extra"), 0o500); err != nil {
		t.Fatal(err)
	}
	freshFailDst := filepath.Join(t.TempDir(), "fresh-fail")
	if err := repo.Hotcopy(ctx, freshFailDst, HotcopyOptions{}); !errors.Is(err, svn.ErrFSCorrupt) {
		_ = os.Chmod(filepath.Join(srcDir, "conf", "extra"), 0o700)
		t.Fatalf("Hotcopy with hook symlink = %v, want ErrFSCorrupt", err)
	}
	if err := os.Chmod(filepath.Join(srcDir, "conf", "extra"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(freshFailDst); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed fresh Hotcopy left %s behind (statErr=%v)", freshFailDst, statErr)
	}
	// 2. Incremental hotcopy onto existing backup must reject source symlink WITHOUT deleting existing backup.
	if err := repo.Hotcopy(ctx, dstDir, HotcopyOptions{Incremental: true}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("incremental Hotcopy with hook symlink = %v, want ErrFSCorrupt", err)
	}
	if _, statErr := os.Stat(filepath.Join(dstDir, "db", "current")); statErr != nil {
		t.Fatalf("failed incremental Hotcopy damaged existing backup: %v", statErr)
	}
	_ = os.Remove(evilLink)

	// 3. Destination internal symlink (e.g. dst/conf -> db) must be rejected before opening or writing.
	if err := os.RemoveAll(filepath.Join(dstDir, "conf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("db", filepath.Join(dstDir, "conf")); err != nil {
		t.Fatal(err)
	}
	if err := repo.Hotcopy(ctx, dstDir, HotcopyOptions{Incremental: true}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("incremental Hotcopy with dst conf->db symlink = %v, want ErrFSCorrupt", err)
	}
}

func TestDumpExplicitRangeZeroAndLoadRangeHooksIgnoreDates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srcDir := filepath.Join(t.TempDir(), "src")
	src, err := Create(ctx, srcDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })

	oldDate := "2001-02-03T04:05:06.000000Z"
	commitSimpleFile(t, src, "/r1.txt", "one\n", "c1")
	if err = src.fs.ChangeRevisionProp(ctx, 1, svnprops.Date, []byte(oldDate), nil, true); err != nil {
		t.Fatal(err)
	}
	commitSimpleFile(t, src, "/r2.txt", "two\n", "c2")
	if err = src.fs.ChangeRevisionProp(ctx, 2, svnprops.Date, []byte(oldDate), nil, true); err != nil {
		t.Fatal(err)
	}
	commitSimpleFile(t, src, "/r3.txt", "three\n", "c3")
	if err = src.fs.ChangeRevisionProp(ctx, 3, svnprops.Date, []byte(oldDate), nil, true); err != nil {
		t.Fatal(err)
	}

	// Explicit "-r 0" dumps only revision 0.
	var r0Dump bytes.Buffer
	var dumpedRevs []svn.Revnum
	if err = src.Dump(ctx, &r0Dump, DumpOptions{
		StartRevision: 0,
		EndRevision:   0,
		ExplicitRange: true,
		Notify: func(r svn.Revnum) error {
			dumpedRevs = append(dumpedRevs, r)
			return nil
		},
	}); err != nil {
		t.Fatalf("Dump -r 0: %v", err)
	}
	if !slices.Equal(dumpedRevs, []svn.Revnum{0}) || strings.Contains(r0Dump.String(), "Revision-number: 1") {
		t.Fatalf("Dump -r 0 included extra revisions: %v\n%s", dumpedRevs, r0Dump.String())
	}

	// Full dump for selective Load test.
	var fullDump bytes.Buffer
	if err = src.Dump(ctx, &fullDump, DumpOptions{}); err != nil {
		t.Fatal(err)
	}

	dstDir := filepath.Join(t.TempDir(), "dst")
	dst, err := Create(ctx, dstDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })

	var hooksCalled []string
	hookedDst := dst.WithHookRunner(func(hCtx context.Context, name string, args []string, _ []byte) (string, error) {
		hooksCalled = append(hooksCalled, name)
		if name == "pre-commit" && len(args) >= 2 {
			if tx, openErr := dst.OpenTxn(hCtx, args[1]); openErr == nil {
				_ = tx.ChangeProperty(hCtx, "svn:txn-user-agent", []byte("hook-agent"))
			}
		}
		return "", nil
	})
	var loadedPairs [][2]svn.Revnum
	if err = hookedDst.Load(ctx, bytes.NewReader(fullDump.Bytes()), LoadOptions{
		StartRevision:     2,
		EndRevision:       2,
		ExplicitRange:     true,
		IgnoreDates:       true,
		UsePreCommitHook:  true,
		UsePostCommitHook: true,
		Notify: func(orig, committed svn.Revnum) error {
			loadedPairs = append(loadedPairs, [2]svn.Revnum{orig, committed})
			return nil
		},
	}); err != nil {
		t.Fatalf("selective Load: %v", err)
	}
	if !slices.Equal(loadedPairs, [][2]svn.Revnum{{2, 1}}) {
		t.Fatalf("loadedPairs = %v, want [[2 1]]", loadedPairs)
	}
	if !slices.Equal(hooksCalled, []string{"pre-commit", "post-commit"}) {
		t.Fatalf("hooksCalled = %v, want [pre-commit post-commit]", hooksCalled)
	}
	props, err := dst.RevisionProps(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if string(props[svnprops.Date]) == oldDate {
		t.Fatalf("IgnoreDates preserved old dump timestamp %q", oldDate)
	}
	if _, leaked := props["svn:txn-user-agent"]; leaked {
		t.Fatal("expected ephemeral svn:txn-user-agent property added by pre-commit hook to be stripped before commit")
	}

	// Pre-commit hook veto aborts Load cleanly without advancing HEAD.
	vetoDst := dst.WithHookRunner(func(_ context.Context, name string, _ []string, _ []byte) (string, error) {
		if name == "pre-commit" {
			return "", svn.NewError(svn.ErrReposHookFailure, "blocked")
		}
		return "", nil
	})
	if err = vetoDst.Load(ctx, bytes.NewReader(fullDump.Bytes()), LoadOptions{
		StartRevision:    3,
		EndRevision:      3,
		ExplicitRange:    true,
		UsePreCommitHook: true,
	}); !errors.Is(err, svn.ErrReposHookFailure) {
		t.Fatalf("vetoed Load = %v, want ErrReposHookFailure", err)
	}
	if y, _ := dst.Youngest(ctx); y != 1 {
		t.Fatalf("youngest after vetoed Load = %d, want 1", y)
	}
	if txns, _ := dst.ListTransactions(ctx); len(txns) != 0 {
		t.Fatalf("leaked transactions after vetoed Load: %v", txns)
	}

	// Post-commit hook MUST still execute when Notify returns an error after commit publication.
	notifyBoom := errors.New("notify failed")
	postRan := false
	postAfterNotifyDst := dst.WithHookRunner(func(_ context.Context, name string, _ []string, _ []byte) (string, error) {
		if name == "post-commit" {
			postRan = true
		}
		return "", nil
	})
	if err = postAfterNotifyDst.Load(ctx, bytes.NewReader(fullDump.Bytes()), LoadOptions{
		StartRevision:     3,
		EndRevision:       3,
		ExplicitRange:     true,
		UsePostCommitHook: true,
		Notify: func(_, _ svn.Revnum) error {
			return notifyBoom
		},
	}); !errors.Is(err, notifyBoom) || !postRan {
		t.Fatalf("Load with Notify error = %v (postRan=%v), want notifyBoom & postRan=true", err, postRan)
	}

	// Selective continuation with shifted copyfrom history:
	// commit r4 in src copying /r2.txt@2 -> /copied-from-r2.txt, load r1..r2 into
	// a non-empty shifted repo (landing as r4..r5), then selectively load r4..r4
	// (after r3) and verify /copied-from-r2.txt resolves copyfrom r2 -> r5!
	txnCopy, err := src.fs.BeginTxn(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	copyRoot, err := txnCopy.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = copyRoot.Copy(ctx, 2, "/r2.txt", "/copied-from-r2.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = txnCopy.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	var copyDump bytes.Buffer
	if err = src.Dump(ctx, &copyDump, DumpOptions{}); err != nil {
		t.Fatal(err)
	}

	shiftedDir := filepath.Join(t.TempDir(), "shifted")
	shifted, err := Create(ctx, shiftedDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shifted.Close() })
	// Seed 3 unrelated revisions so loaded r1..r2 land at r4..r5.
	commitSimpleFile(t, shifted, "/seed1", "s1\n", "s1")
	commitSimpleFile(t, shifted, "/seed2", "s2\n", "s2")
	commitSimpleFile(t, shifted, "/seed3", "s3\n", "s3")
	if err = shifted.Load(ctx, bytes.NewReader(copyDump.Bytes()), LoadOptions{
		StartRevision: 1,
		EndRevision:   2,
		ExplicitRange: true,
		UUID:          UUIDIgnore,
	}); err != nil {
		t.Fatalf("shifted Load r1..r2: %v", err)
	}
	if err = shifted.Load(ctx, bytes.NewReader(copyDump.Bytes()), LoadOptions{
		StartRevision: 3,
		EndRevision:   4,
		ExplicitRange: true,
		UUID:          UUIDIgnore,
	}); err != nil {
		t.Fatalf("shifted continuation Load r3..r4: %v", err)
	}
	r7Root, _, err := shifted.Root(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	copiedBytes, err := ReadFile(ctx, r7Root, "/copied-from-r2.txt")
	if err != nil || string(copiedBytes) != "two\n" {
		t.Fatalf("copied-from-r2.txt in shifted r7 = (%q, %v), want %q", copiedBytes, err, "two\n")
	}
	_ = fsfs.CompressionZlib
}
