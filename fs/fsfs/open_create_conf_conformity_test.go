package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestOpenNonRegularMetadataAndConfinedSetUUIDConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	for _, relTarget := range []string{"db/fs-type", "db/format", "db/fsfs.conf"} {
		repoDir := filepath.Join(t.TempDir(), "repo")
		created, err := Create(ctx, repoDir, CreateOptions{Format: 8})
		if err != nil {
			t.Fatalf("Create(%s): %v", relTarget, err)
		}
		testutil.Close(t, created)

		full := filepath.Join(repoDir, filepath.FromSlash(relTarget))
		_ = os.Remove(full)
		if err = os.MkdirAll(full, 0o750); err != nil {
			t.Fatalf("MkdirAll(%s): %v", relTarget, err)
		}
		_, openErr := Open(ctx, repoDir)
		if !errors.Is(openErr, svn.ErrFSCorrupt) || !strings.Contains(openErr.Error(), "not a regular file") {
			t.Fatalf("Open(directory at %s) = %v, want ErrFSCorrupt not a regular file", relTarget, openErr)
		}
	}

	verifyConfinedSetUUIDAndPermissions(t)
}

func verifyConfinedSetUUIDAndPermissions(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "setuuid-repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	origInstance := fsys.InstanceID()
	if origInstance == "" {
		t.Fatal("expected non-empty format 8 InstanceID")
	}

	uuidPath := filepath.Join(repoDir, "db", "uuid")
	currentPath := filepath.Join(repoDir, "db", "current")
	if runtime.GOOS != "windows" {
		if err = os.Chmod(currentPath, 0o640); err != nil {
			t.Fatalf("Chmod(current): %v", err)
		}
		if err = os.Chmod(uuidPath, 0o600); err != nil {
			t.Fatalf("Chmod(uuid): %v", err)
		}
	}

	const newUUID = "11111111-2222-4333-8444-555555555555"
	if err = fsys.SetUUID(ctx, newUUID); err != nil {
		t.Fatalf("SetUUID: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(uuidPath)
		if statErr != nil {
			t.Fatalf("Stat(db/uuid) after SetUUID: %v", statErr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("db/uuid mode after SetUUID = %v, want 0600", info.Mode().Perm())
		}
	}
	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open after SetUUID: %v", err)
	}
	defer testutil.Close(t, reopened)
	gotUUID, err := reopened.UUID(ctx)
	if err != nil || gotUUID != newUUID || reopened.InstanceID() != origInstance {
		t.Fatalf("reopened UUID/InstanceID = (%q, %q, %v), want (%q, %q, nil)", gotUUID, reopened.InstanceID(), err, newUUID, origInstance)
	}

	// Symlink at db/uuid must be rejected with ErrFSCorrupt without touching external target.
	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "outside-uuid")
	if err = os.WriteFile(outsideTarget, []byte("keep-intact\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(outsideTarget): %v", err)
	}
	_ = os.Remove(uuidPath)
	if symErr := os.Symlink(outsideTarget, uuidPath); symErr != nil {
		if runtime.GOOS == "windows" {
			return
		}
		t.Fatalf("Symlink(db/uuid): %v", symErr)
	}
	if err = fsys.SetUUID(ctx, "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("SetUUID(symlinked db/uuid) = %v, want ErrFSCorrupt", err)
	}
	outsideBytes, err := os.ReadFile(outsideTarget) //nolint:gosec // test temp file verification
	if err != nil || string(outsideBytes) != "keep-intact\n" {
		t.Fatalf("outsideTarget after rejected SetUUID = %q (err=%v), want keep-intact", outsideBytes, err)
	}
}

func TestLoadRepoMetaConcurrentMutationNoTornCache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "concurrent-meta")
	seed, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, seed) })

	sharedCache := NewCache(DefaultCacheConfig())
	uuids := [...]string{
		"10000000-0000-4000-8000-000000000001",
		"10000000-0000-4000-8000-000000000002",
		"10000000-0000-4000-8000-000000000003",
		"10000000-0000-4000-8000-000000000004",
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := range 24 {
			_ = seed.SetUUID(ctx, uuids[i%len(uuids)])
		}
	}()
	for range 2 {
		go func() {
			defer wg.Done()
			for range 24 {
				h, oErr := OpenWithCache(ctx, repoDir, sharedCache)
				if oErr != nil {
					t.Errorf("OpenWithCache during concurrent SetUUID: %v", oErr)
					return
				}
				_ = h.Close()
			}
		}()
	}
	wg.Wait()

	const finalUUID = "99999999-8888-4777-8666-555555555555"
	if err = seed.SetUUID(ctx, finalUUID); err != nil {
		t.Fatalf("final SetUUID: %v", err)
	}
	settled, err := OpenWithCache(ctx, repoDir, sharedCache)
	if err != nil {
		t.Fatalf("settled OpenWithCache: %v", err)
	}
	defer testutil.Close(t, settled)
	got, err := settled.UUID(ctx)
	if err != nil || got != finalUUID {
		t.Fatalf("settled UUID = (%q, %v), want (%q, nil)", got, err, finalUUID)
	}
}

func TestCreateCompressionMatrixCancelAndZeroAllocConfigBool(t *testing.T) {
	// Not parallel: testing.AllocsPerRun requires no concurrent parallel tests.
	ctx := t.Context()

	cases := []struct {
		format      int
		compression Compression
		wantCode    svn.Code
	}{
		{1, "", 0},
		{1, CompressionNone, 0},
		{1, CompressionZlib, svn.ErrFSUnsupportedFormat},
		{2, CompressionZlib, 0},
		{2, CompressionNone, svn.ErrFSUnsupportedFormat},
		{3, "zlib-5", svn.ErrFSUnsupportedFormat},
		{4, CompressionNone, 0},
		{4, "zlib-9", 0},
		{7, CompressionLZ4, svn.ErrFSUnsupportedFormat},
		{8, CompressionLZ4, 0},
		{8, "zlib-0", svn.ErrIncorrectParams},
		{8, "bogus", svn.ErrIncorrectParams},
	}
	for _, tc := range cases {
		err := validateCreateCompression(tc.format, tc.compression)
		if tc.wantCode == 0 && err != nil {
			t.Fatalf("validateCreateCompression(%d, %q) = %v, want nil", tc.format, tc.compression, err)
		}
		if tc.wantCode != 0 && !errors.Is(err, tc.wantCode) {
			t.Fatalf("validateCreateCompression(%d, %q) = %v, want %v", tc.format, tc.compression, err, tc.wantCode)
		}
	}

	// Pre-canceled Create cleans up without leaving a partial directory.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	canceledRepo := filepath.Join(t.TempDir(), "canceled-create")
	if _, err := Create(canceledCtx, canceledRepo, CreateOptions{Format: 8}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Create(canceled) = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(canceledRepo); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceledRepo exists after canceled Create: %v", statErr)
	}

	doc, err := config.Parse(bytes.NewReader([]byte("[caches]\nfail-stop = TrUe\n[debug]\nverify-before-commit = OfF\n")))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		v1, e1 := configBool(doc, "caches", "fail-stop", false)
		v2, e2 := configBool(doc, "debug", "verify-before-commit", true)
		if e1 != nil || !v1 || e2 != nil || v2 {
			t.Fatalf("configBool = (%v,%v) (%v,%v)", v1, e1, v2, e2)
		}
	})
	if allocs != 0 {
		t.Fatalf("configBool allocated %.1f objects/op, want 0", allocs)
	}

	verifyMidReadMutationSkipsCaching(t)
	verifyUUIDEntropyFailureAndRenameContextCancel(t)
}

type failingEntropyReader struct{ err error }

func (r failingEntropyReader) Read([]byte) (int, error) { return 0, r.err }

func verifyUUIDEntropyFailureAndRenameContextCancel(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	origReader := uuidEntropyReader
	simErr := errors.New("simulated CSPRNG failure")
	uuidEntropyReader = failingEntropyReader{err: simErr}
	defer func() { uuidEntropyReader = origReader }()

	failRepo := filepath.Join(t.TempDir(), "entropy-fail")
	if _, err := Create(ctx, failRepo, CreateOptions{Format: 8}); !errors.Is(err, simErr) {
		t.Fatalf("Create(failing entropy) = %v, want %v", err, simErr)
	}
	if _, statErr := os.Stat(failRepo); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failRepo left behind on entropy failure: %v", statErr)
	}
	// Monotonic fallback in randomUUID never emits duplicate zeroed UUIDs.
	u1, u2 := randomUUID(), randomUUID()
	if u1 == u2 {
		t.Fatalf("randomUUID fallback produced duplicate UUID %q", u1)
	}
	uuidEntropyReader = origReader

	rootDir := t.TempDir()
	dbRoot, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err = renameInRootWithRetry(cCtx, dbRoot, "src", "dst"); !errors.Is(err, context.Canceled) {
		t.Fatalf("renameInRootWithRetry(canceled) = %v, want context.Canceled", err)
	}
}

func verifyMidReadMutationSkipsCaching(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "deterministic-torn-stamp")
	seed, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer testutil.Close(t, seed)

	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	cache := NewCache(DefaultCacheConfig())
	const mutatedUUID = "77777777-6666-4555-8444-333333333333"
	mutated := false
	repoMetaAfterReadHook = func() {
		if mutated {
			return
		}
		mutated = true
		if sErr := seed.SetUUID(ctx, mutatedUUID); sErr != nil {
			t.Errorf("SetUUID inside repoMetaAfterReadHook: %v", sErr)
		}
	}
	defer func() { repoMetaAfterReadHook = nil }()

	opened, err := OpenWithCache(ctx, absRepo, cache)
	if err != nil {
		t.Fatalf("OpenWithCache during mid-read mutation: %v", err)
	}
	_ = opened.Close()
	if !mutated {
		t.Fatal("expected repoMetaAfterReadHook to fire during cold OpenWithCache")
	}
	if _, ok := cache.repos.get(absRepo); ok || cache.repos.entryCount() != 0 {
		t.Fatalf("torn loadRepoMeta inserted entry into cache.repos (count=%d), want 0", cache.repos.entryCount())
	}

	// Subsequent uncontended OpenWithCache populates cache.repos with mutatedUUID.
	repoMetaAfterReadHook = nil
	settled, err := OpenWithCache(ctx, absRepo, cache)
	if err != nil {
		t.Fatalf("OpenWithCache(settled): %v", err)
	}
	defer testutil.Close(t, settled)
	gotUUID, err := settled.UUID(ctx)
	if err != nil || gotUUID != mutatedUUID || cache.repos.entryCount() != 1 {
		t.Fatalf("settled OpenWithCache = (uuid=%q, count=%d, err=%v), want (%q, 1, nil)", gotUUID, cache.repos.entryCount(), err, mutatedUUID)
	}
}
