package fsfs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestOpenInvalidRepositoryFormatNumber(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "format")
	if err := os.WriteFile(path, []byte("invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Open(t.Context(), dir)
	if !errors.Is(err, svn.ErrBadVersionFileFormat) || !errors.Is(err, strconv.ErrSyntax) || !strings.Contains(err.Error(), path) {
		t.Fatalf("expected ErrBadVersionFileFormat with path and parse cause, got %v", err)
	}
}

func TestReadBoundedFileRejectsOversizedMetadata(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "manifest")
	if err := os.WriteFile(file, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := readBoundedFile(file, 10); err != nil || string(data) != "0123456789" {
		t.Fatalf("at limit: data=%q err=%v", data, err)
	}
	if _, err := readBoundedFile(file, 9); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("over limit: err=%v, want ErrFSCorrupt", err)
	}
}

func TestOpenFixtureFormats(t *testing.T) {
	t.Parallel()
	for _, number := range []int{1, 2, 3, 4, 6, 7, 8} {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			repository := extractFixture(t, number)
			filesystem, err := Open(t.Context(), repository)
			if err != nil {
				t.Fatal(err)
			}
			if filesystem.Format().Number != number {
				t.Fatalf("format=%d", filesystem.Format().Number)
			}
			wantAddressing := AddressingPhysical
			if number >= 7 {
				wantAddressing = AddressingLogical
			}
			if filesystem.Format().Addressing != wantAddressing {
				t.Fatalf("addressing=%s", filesystem.Format().Addressing)
			}
			if revision, err := filesystem.YoungestRevision(t.Context()); err != nil || revision != 4 {
				t.Fatalf("youngest=%d error=%v", revision, err)
			}
		})
	}
}

func TestRevisionRootsInFixtureFormats(t *testing.T) {
	t.Parallel()
	for _, number := range []int{1, 2, 3, 4, 6, 7, 8} {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			filesystem, err := Open(t.Context(), extractFixture(t, number))
			if err != nil {
				t.Fatal(err)
			}
			for revision := int64(0); revision <= 4; revision++ {
				root, err := filesystem.RevisionRoot(t.Context(), svn.Revnum(revision))
				if err != nil {
					t.Fatalf("r%d: %v", revision, err)
				}
				kind, err := root.CheckPath(t.Context(), "/")
				if err != nil || kind != svn.NodeDir || root.Revision() != svn.Revnum(revision) {
					t.Fatalf("r%d: kind=%s revision=%d error=%v", revision, kind, root.Revision(), err)
				}
			}
		})
	}
}

func TestReadTreesInFixtureFormats(t *testing.T) {
	t.Parallel()
	wantReadme := []byte("go-svn fixture\nsecond line\n")
	for _, number := range []int{1, 2, 3, 4, 6, 7, 8} {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			filesystem, err := Open(t.Context(), extractFixture(t, number))
			if err != nil {
				t.Fatal(err)
			}
			root, err := filesystem.RevisionRoot(t.Context(), 3)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := root.DirEntries(t.Context(), "trunk")
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 2 || entries[0].Name != "README.txt" || entries[1].Name != "run.sh" {
				t.Fatalf("entries=%v", entries)
			}
			var contents bytes.Buffer
			if err = root.FileContents(t.Context(), "/trunk/README.txt", &contents); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(contents.Bytes(), wantReadme) {
				t.Fatalf("README=%q", contents.Bytes())
			}
			properties, err := root.NodeProps(t.Context(), "trunk/README.txt")
			if err != nil {
				t.Fatal(err)
			}
			if string(properties["svn:eol-style"]) != "LF" {
				t.Fatalf("properties=%v", properties)
			}
			root4, err := filesystem.RevisionRoot(t.Context(), 4)
			if err != nil {
				t.Fatal(err)
			}
			entries, err = root4.DirEntries(t.Context(), "trunk")
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name != "README.txt" {
				t.Fatalf("r4 entries=%v", entries)
			}
			kind, err := root4.CheckPath(t.Context(), "trunk/run.sh")
			if err != nil || kind != svn.NodeNone {
				t.Fatalf("deleted kind=%s error=%v", kind, err)
			}
			changes, err := root4.PathsChanged(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if change, ok := changes["/trunk/run.sh"]; !ok || change.Kind != "delete" || change.NodeKind != svn.NodeFile {
				t.Fatalf("changes=%v", changes)
			}
		})
	}
}

func TestRevisionPropsErrorChain(t *testing.T) {
	t.Parallel()
	f := concurrentRepo(t)
	defer func() { txnOK(t, f.Close()) }()
	name, _, err := f.revpropPathResolved(t.Context(), 0, true)
	txnOK(t, err)
	txnOK(t, os.Remove(name))
	_, err = f.RevisionProps(t.Context(), 0)
	if !errors.Is(err, svn.ErrFSNoSuchRevision) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing revprops: %v", err)
	}
	txnOK(t, os.WriteFile(name, nil, 0o600))
	_, err = f.RevisionProps(t.Context(), 0)
	if code, _ := svn.ErrorCode(err); code != svn.ErrFSCorrupt || !errors.Is(err, svn.ErrIncompleteData) {
		t.Fatalf("corrupt revprops: %v", err)
	}
}

func TestRevisionPropsInFixtureFormats(t *testing.T) {
	t.Parallel()
	for _, number := range []int{1, 2, 3, 4, 6, 7, 8} {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			filesystem, err := Open(t.Context(), extractFixture(t, number))
			if err != nil {
				t.Fatal(err)
			}
			for revision := svn.Revnum(0); revision <= 4; revision++ {
				properties, propsErr := filesystem.RevisionProps(t.Context(), revision)
				if propsErr != nil {
					t.Fatalf("r%d: %v", revision, propsErr)
				}
				if revision > 0 && strings.TrimSpace(string(properties["svn:author"])) != "fixture" {
					t.Fatalf("r%d properties=%v", revision, properties)
				}
			}
			properties, err := filesystem.RevisionProps(t.Context(), 4)
			if err != nil || strings.TrimSpace(string(properties["svn:log"])) != "delete executable" {
				t.Fatalf("r4 properties=%v error=%v", properties, err)
			}
		})
	}
}

func extractFixture(t *testing.T, number int) string {
	t.Helper()
	archive, err := os.Open(filepath.Join("..", "..", "testdata", "fsfs", "format"+strconv.Itoa(number)+".tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, archive)
	compressed, err := gzip.NewReader(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, compressed)
	destination := t.TempDir()
	root, err := os.OpenRoot(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, root)
	reader := tar.NewReader(compressed)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.FromSlash(header.Name)
		if header.FileInfo().IsDir() {
			if err = root.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err = root.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if header.Typeflag != tar.TypeReg || header.Size > 64<<20 {
			t.Fatalf("unexpected fixture entry %q (%d bytes)", path, header.Size)
		}
		file, err := root.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, header.FileInfo().Mode())
		if err != nil {
			t.Fatal(err)
		}
		_, copyErr := io.CopyN(file, reader, header.Size)
		testutil.Close(t, file)
		if copyErr != nil {
			t.Fatal(copyErr)
		}
	}
	return filepath.Join(destination, "format"+strconv.Itoa(number))
}

func TestOpenWithCacheReusesRepoMetadataAndDetectsChanges(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "repo")
	created, err := Create(t.Context(), dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, created)

	cache := NewCache(DefaultCacheConfig())
	f1, err := OpenWithCache(t.Context(), dir, cache)
	if err != nil {
		t.Fatal(err)
	}
	origUUID, _ := f1.UUID(t.Context())
	if cache.repos.entryCount() != 1 {
		t.Fatalf("expected 1 cached repo metadata entry, got %d", cache.repos.entryCount())
	}
	testutil.Close(t, f1)

	// Second open hits cached metadata.
	f2, err := OpenWithCache(t.Context(), dir, cache)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := f2.UUID(t.Context()); got != origUUID {
		t.Fatalf("cached UUID = %q, want %q", got, origUUID)
	}
	if setErr := f2.SetUUID(t.Context(), "11111111-2222-3333-4444-555555555555"); setErr != nil {
		t.Fatal(setErr)
	}
	testutil.Close(t, f2)

	// SetUUID must invalidate cached repo metadata even within the same mtime tick.
	f3, err := OpenWithCache(t.Context(), dir, cache)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := f3.UUID(t.Context()); got != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("updated UUID = %q", got)
	}
	testutil.Close(t, f3)

	// fsfs.conf modifications must also be detected via file stamp change.
	if writeErr := os.WriteFile(filepath.Join(dir, "db", "fsfs.conf"), []byte("[rep-sharing]\nenable-rep-sharing = false\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	f4, err := OpenWithCache(t.Context(), dir, cache)
	if err != nil {
		t.Fatal(err)
	}
	if f4.Config().EnableRepSharing {
		t.Fatal("expected EnableRepSharing=false after fsfs.conf update")
	}
	testutil.Close(t, f4)
}

func TestFSFSSlice1HardeningAndConformity(t *testing.T) {
	ctx := t.Context()

	// ParseID rejects empty node or copy components (libsvn_fs_fs/id.c).
	for _, bad := range []string{"..r0/0", ".0.r1/2", "0..r1/2", "0.0.r-1/0", "0.0.r0/-1"} {
		if _, err := ParseID(bad); !errors.Is(err, svn.ErrFSGeneral) {
			t.Fatalf("ParseID(%q) = %v, want ErrFSGeneral", bad, err)
		}
	}
	if id, err := ParseID("0.0.r0/0"); err != nil || id.Node != "0" || id.Copy != "0" {
		t.Fatalf("ParseID(valid) = (%+v, %v)", id, err)
	}

	// Nil *FS SetUUID and whitespace-containing UUIDs are rejected cleanly.
	var nilFS *FS
	if err := nilFS.SetUUID(ctx, "11111111-2222-3333-4444-555555555555"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil SetUUID = %v, want ErrIncorrectParams", err)
	}

	dir := filepath.Join(t.TempDir(), "repo")
	created, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	for _, badUUID := range []string{"", " ", "a b", "uuid\t1", "uuid\n2"} {
		if setErr := created.SetUUID(ctx, badUUID); !errors.Is(setErr, svn.ErrIncorrectParams) {
			t.Fatalf("SetUUID(%q) = %v, want ErrIncorrectParams", badUUID, setErr)
		}
	}
	testutil.Close(t, created)

	// OpenWithOptions and readCache.getOrLoad tolerate nil ctx without panicking.
	var nilCtx context.Context
	opened, err := OpenWithOptions(nilCtx, dir, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenWithOptions(nil ctx) = %v", err)
	}
	if got, loadErr := opened.repos.getOrLoad(nilCtx, "k", func(context.Context) (cachedRepoMeta, int, error) {
		return cachedRepoMeta{uuid: "ok"}, 64, nil
	}); loadErr != nil || got.uuid != "ok" {
		t.Fatalf("getOrLoad(nil ctx) = (%+v, %v)", got, loadErr)
	}
	testutil.Close(t, opened)

	// Non-regular and oversized fsfs.conf are rejected cleanly.
	confDir := t.TempDir()
	if _, confErr := readConfig(confDir, 8); !errors.Is(confErr, svn.ErrFSCorrupt) {
		t.Fatalf("directory fsfs.conf = %v, want ErrFSCorrupt", confErr)
	}
	oversizedConf := filepath.Join(confDir, "fsfs.conf")
	if writeErr := os.WriteFile(oversizedConf, bytes.Repeat([]byte("a"), maxFSFSConfBytes+1), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, confErr := readConfig(oversizedConf, 8); !errors.Is(confErr, svn.ErrFSCorrupt) {
		t.Fatalf("oversized fsfs.conf = %v, want ErrFSCorrupt", confErr)
	}

	// Oversized db/uuid is rejected cleanly by maxSmallMetadataBytes.
	if writeErr := os.WriteFile(filepath.Join(dir, "db", "uuid"), bytes.Repeat([]byte("a"), int(maxSmallMetadataBytes)+1), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, openErr := Open(ctx, dir); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("Open oversized db/uuid = %v, want ErrFSCorrupt", openErr)
	}

	// lockWithinDepth matches accurately with 0 heap allocations.
	if !lockWithinDepth("/trunk", "/trunk", svn.DepthEmpty) ||
		lockWithinDepth("/trunk", "/trunk/a", svn.DepthEmpty) ||
		!lockWithinDepth("/trunk", "/trunk/a", svn.DepthFiles) ||
		lockWithinDepth("/trunk", "/trunk/a/b", svn.DepthFiles) ||
		!lockWithinDepth("/trunk", "/trunk/a/b", svn.DepthInfinity) ||
		lockWithinDepth("/trunk", "/trunk2/a", svn.DepthInfinity) ||
		!lockWithinDepth("/", "/a", svn.DepthFiles) ||
		lockWithinDepth("/", "/a/b", svn.DepthFiles) {
		t.Fatal("lockWithinDepth returned unexpected result")
	}
	allocs := testing.AllocsPerRun(50, func() {
		if !lockWithinDepth("/trunk", "/trunk/a", svn.DepthFiles) {
			t.Fatal("expected match")
		}
	})
	if allocs != 0 {
		t.Fatalf("lockWithinDepth allocs/op = %v, want 0", allocs)
	}
}

func TestOpenGoNilGuardsZeroAllocNumberAndRegularStamp(t *testing.T) {
	// Nil *FS receiver never panics across all exported methods.
	var nilFS *FS
	var nilCtx context.Context
	if nilFS.Path() != "" || nilFS.InstanceID() != "" || nilFS.MinUnpackedRevision() != svn.InvalidRevnum {
		t.Fatal("unexpected non-zero value from nil *FS accessors")
	}
	_ = nilFS.Format()
	_ = nilFS.Config()
	if _, err := nilFS.UUID(nilCtx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil UUID = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilFS.YoungestRevision(nilCtx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil YoungestRevision = %v, want ErrIncorrectParams", err)
	}

	// UUID, SetUUID, and YoungestRevision tolerate nil ctx on a valid *FS.
	dir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(t.Context(), dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, f)
	if _, err = f.UUID(nilCtx); err != nil {
		t.Fatalf("UUID(nil ctx) = %v", err)
	}
	if rev, revErr := f.YoungestRevision(nilCtx); revErr != nil || rev != 0 {
		t.Fatalf("YoungestRevision(nil ctx) = (%d, %v), want (0, nil)", rev, revErr)
	}
	if err = f.SetUUID(nilCtx, "22222222-3333-4444-5555-666666666666"); err != nil {
		t.Fatalf("SetUUID(nil ctx) = %v", err)
	}

	// statFileStamp rejects non-regular paths (directories).
	tmpRoot, rootErr := os.OpenRoot(t.TempDir())
	if rootErr != nil {
		t.Fatal(rootErr)
	}
	defer func() { _ = tmpRoot.Close() }()
	if _, stampErr := statFileStamp(tmpRoot, "."); stampErr == nil {
		t.Fatal("statFileStamp accepted a directory")
	}

	// parseLeadingInt64 handles trailing legacy counters and whitespace with 0 allocs.
	raw := []byte("  42 1a 2b\n")
	if got, parseErr := parseLeadingInt64(raw); parseErr != nil || got != 42 {
		t.Fatalf("parseLeadingInt64 = (%d, %v), want (42, nil)", got, parseErr)
	}
	if _, parseErr := parseLeadingInt64([]byte("  \t\n")); !errors.Is(parseErr, errEmptyFile) {
		t.Fatalf("parseLeadingInt64(empty) = %v, want errEmptyFile", parseErr)
	}
	allocs := testing.AllocsPerRun(50, func() {
		if got, parseErr := parseLeadingInt64(raw); parseErr != nil || got != 42 {
			t.Fatalf("got (%d, %v)", got, parseErr)
		}
	})
	if allocs != 0 {
		t.Fatalf("parseLeadingInt64 allocs/op = %v, want 0", allocs)
	}
}
