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

func TestOpenFixtureFormats(t *testing.T) {
	for _, number := range []int{1, 2, 3, 4, 6, 7, 8} {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			repository := extractFixture(t, number)
			filesystem, err := Open(context.Background(), repository)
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
			if revision, err := filesystem.YoungestRevision(context.Background()); err != nil || revision != 4 {
				t.Fatalf("youngest=%d error=%v", revision, err)
			}
		})
	}
}

func TestRevisionRootsInFixtureFormats(t *testing.T) {
	for _, number := range []int{1, 2, 3, 4, 6, 7, 8} {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			filesystem, err := Open(context.Background(), extractFixture(t, number))
			if err != nil {
				t.Fatal(err)
			}
			for revision := int64(0); revision <= 4; revision++ {
				root, err := filesystem.RevisionRoot(context.Background(), svn.Revnum(revision))
				if err != nil {
					t.Fatalf("r%d: %v", revision, err)
				}
				kind, err := root.CheckPath(context.Background(), "/")
				if err != nil || kind != svn.NodeDir || root.Revision() != svn.Revnum(revision) {
					t.Fatalf("r%d: kind=%s revision=%d error=%v", revision, kind, root.Revision(), err)
				}
			}
		})
	}
}

func TestReadTreesInFixtureFormats(t *testing.T) {
	wantReadme := []byte("go-svn fixture\nsecond line\n")
	for _, number := range []int{1, 2, 3, 4, 6, 7, 8} {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			filesystem, err := Open(context.Background(), extractFixture(t, number))
			if err != nil {
				t.Fatal(err)
			}
			root, err := filesystem.RevisionRoot(context.Background(), 3)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := root.DirEntries(context.Background(), "trunk")
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 2 || entries[0].Name != "README.txt" || entries[1].Name != "run.sh" {
				t.Fatalf("entries=%v", entries)
			}
			var contents bytes.Buffer
			if fileContentsErr := root.FileContents(context.Background(), "/trunk/README.txt", &contents); fileContentsErr != nil {
				t.Fatal(fileContentsErr)
			}
			if !bytes.Equal(contents.Bytes(), wantReadme) {
				t.Fatalf("README=%q", contents.Bytes())
			}
			properties, err := root.NodeProps(context.Background(), "trunk/README.txt")
			if err != nil {
				t.Fatal(err)
			}
			if string(properties["svn:eol-style"]) != "LF" {
				t.Fatalf("properties=%v", properties)
			}
			root4, err := filesystem.RevisionRoot(context.Background(), 4)
			if err != nil {
				t.Fatal(err)
			}
			entries, err = root4.DirEntries(context.Background(), "trunk")
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name != "README.txt" {
				t.Fatalf("r4 entries=%v", entries)
			}
			kind, err := root4.CheckPath(context.Background(), "trunk/run.sh")
			if err != nil || kind != svn.NodeNone {
				t.Fatalf("deleted kind=%s error=%v", kind, err)
			}
			changes, err := root4.PathsChanged(context.Background())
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
	f := concurrentRepo(t)
	defer func() { txnOK(t, f.Close()) }()
	name, _, err := f.revpropPath(0)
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
	for _, number := range []int{1, 2, 3, 4, 6, 7, 8} {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			filesystem, err := Open(context.Background(), extractFixture(t, number))
			if err != nil {
				t.Fatal(err)
			}
			for revision := svn.Revnum(0); revision <= 4; revision++ {
				properties, revisionPropsErr := filesystem.RevisionProps(context.Background(), revision)
				if revisionPropsErr != nil {
					t.Fatalf("r%d: %v", revision, revisionPropsErr)
				}
				if revision > 0 && strings.TrimSpace(string(properties["svn:author"])) != "fixture" {
					t.Fatalf("r%d properties=%v", revision, properties)
				}
			}
			properties, err := filesystem.RevisionProps(context.Background(), 4)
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
	defer archive.Close()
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
			if mkdirAllErr := root.MkdirAll(path, 0o755); mkdirAllErr != nil {
				t.Fatal(mkdirAllErr)
			}
			continue
		}
		if mkdirAllErr := root.MkdirAll(filepath.Dir(path), 0o755); mkdirAllErr != nil {
			t.Fatal(mkdirAllErr)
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
	dir := filepath.Join(t.TempDir(), "repo")
	created, err := Create(t.Context(), dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	_ = created.Close()

	cache := NewCache(DefaultCacheConfig())
	f1, err := OpenWithCache(t.Context(), dir, cache)
	if err != nil {
		t.Fatal(err)
	}
	origUUID, _ := f1.UUID(t.Context())
	if cache.repos.entryCount() != 1 {
		t.Fatalf("expected 1 cached repo metadata entry, got %d", cache.repos.entryCount())
	}
	_ = f1.Close()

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
	_ = f2.Close()

	// SetUUID must invalidate cached repo metadata even within the same mtime tick.
	f3, err := OpenWithCache(t.Context(), dir, cache)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := f3.UUID(t.Context()); got != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("updated UUID = %q", got)
	}
	_ = f3.Close()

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
	_ = f4.Close()
}
