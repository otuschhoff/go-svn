package fsfs

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func TestOpenMetadataAndConfig(t *testing.T) {
	t.Parallel()
	repository := extractFixture(t, 8)
	configuration := []byte("[caches]\nfail-stop = yes\n[deltification]\ncompression = zlib-9\n[io]\nblock-size = 32\nl2p-page-size = 4096\np2l-page-size = 512\n")
	if err := os.WriteFile(filepath.Join(repository, "db", "fsfs.conf"), configuration, 0o644); err != nil {
		t.Fatal(err)
	}
	filesystem, err := Open(t.Context(), repository)
	if err != nil {
		t.Fatal(err)
	}
	if !filesystem.Config().FailStop || filesystem.Config().Compression != CompressionZlib || filesystem.Config().CompressionLevel != 9 {
		t.Fatalf("config = %+v", filesystem.Config())
	}
	if filesystem.Config().BlockSize != 32*1024 || filesystem.Config().L2PPageSize != 4096 || filesystem.Config().P2LPageSize != 512*1024 {
		t.Fatalf("I/O config = %+v", filesystem.Config())
	}
	if filesystem.MinUnpackedRevision() != 4 {
		t.Fatalf("min unpacked revision = %d", filesystem.MinUnpackedRevision())
	}
	opened, err := fsapi.Open(t.Context(), repository)
	if err != nil || opened.Path() != repository {
		t.Fatalf("fs.Open path = %v, error = %v", opened, err)
	}
}

func TestOpenRejectsMalformedMetadata(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		file string
		data string
		code svn.Code
	}{
		{name: "config syntax", file: "fsfs.conf", data: "[io\n", code: svn.ErrFSCorrupt},
		{name: "config value", file: "fsfs.conf", data: "[io]\nblock-size = 3\n", code: svn.ErrFSCorrupt},
		{name: "minimum", file: "min-unpacked-rev", data: "-1\n", code: svn.ErrFSCorrupt},
		{name: "format", file: "format", data: "9\n", code: svn.ErrFSUnsupportedFormat},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository := extractFixture(t, 8)
			name := filepath.Join(repository, "db", test.file)
			if err := os.Chmod(name, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(name, []byte(test.data), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := Open(t.Context(), repository)
			if !errors.Is(err, test.code) {
				t.Fatalf("error = %v, want %v", err, test.code)
			}
		})
	}
}

func TestLogicalIndexCorruption(t *testing.T) {
	t.Parallel()
	filesystem, err := Open(t.Context(), extractFixture(t, 8))
	if err != nil {
		t.Fatal(err)
	}
	name, _, _, err := filesystem.revisionPath(t.Context(), 4)
	if err != nil {
		t.Fatal(err)
	}
	data := testutil.ReadFile(t, name)
	footer, err := parseLogicalFooter(data)
	if err != nil {
		t.Fatal(err)
	}
	data[int(footer.p2lOffset)+len("P2L-INDEX\n")] ^= 1
	if err := os.Chmod(name, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := filesystem.Verify(t.Context(), 4, 4); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("error = %v", err)
	}
}

func TestLogicalIndexesForEveryFixtureRevision(t *testing.T) {
	t.Parallel()
	for _, format := range []int{7, 8} {
		t.Run(strconv.Itoa(format), func(t *testing.T) {
			filesystem, err := Open(t.Context(), extractFixture(t, format))
			if err != nil {
				t.Fatal(err)
			}
			youngest, err := filesystem.YoungestRevision(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := filesystem.Verify(t.Context(), 0, youngest); err != nil {
				t.Fatal(err)
			}
			for revision := svn.Revnum(0); revision <= youngest; revision++ {
				file, err := filesystem.openRevision(t.Context(), revision)
				if err != nil {
					t.Fatalf("r%d: %v", revision, err)
				}
				if closeErr := file.close(); closeErr != nil {
					t.Fatalf("r%d close: %v", revision, closeErr)
				}
				if len(file.index.revisions[revision-file.first]) == 0 {
					t.Fatalf("r%d has no logical items", revision)
				}
			}
		})
	}
}

func TestMissingFSFSFormatMeansFormatOne(t *testing.T) {
	t.Parallel()
	repository := extractFixture(t, 1)
	name := filepath.Join(repository, "db", "format")
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	filesystem, err := Open(t.Context(), repository)
	if err != nil {
		t.Fatal(err)
	}
	if filesystem.Format().Number != 1 {
		t.Fatalf("format = %d", filesystem.Format().Number)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatalf("read created format file: %v", err)
	}
}

func TestNodeOriginMatchesOldestHistory(t *testing.T) {
	t.Parallel()
	filesystem, err := Open(t.Context(), extractFixture(t, 8))
	if err != nil {
		t.Fatal(err)
	}
	root, err := filesystem.RevisionRoot(t.Context(), 4)
	if err != nil {
		t.Fatal(err)
	}
	history, err := root.NodeHistory(t.Context(), "/trunk/README.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := root.NodeOrigin(t.Context(), "/trunk/README.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) == 0 || origin != history[len(history)-1].Revision {
		t.Fatalf("origin = %d, history = %v", origin, history)
	}
}

func TestReadLocks(t *testing.T) {
	t.Parallel()
	repository := extractFixture(t, 8)
	filesystem, err := Open(t.Context(), repository)
	if err != nil {
		t.Fatal(err)
	}
	writeTestLock(t, filesystem, svn.Lock{Path: "/trunk/README.txt", Token: "opaquelocktoken:test", Owner: "alice", Comment: "editing", IsDAVComment: true, CreationDate: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}) //nolint:gosec // Synthetic SVN lock token in a temporary repository.
	lock, err := filesystem.GetLock(t.Context(), "trunk/README.txt")
	if err != nil || lock == nil || lock.Owner != "alice" || !lock.IsDAVComment {
		t.Fatalf("lock = %+v, error = %v", lock, err)
	}
	locks, err := filesystem.GetLocks(t.Context(), "/trunk", svn.DepthFiles)
	if err != nil || len(locks) != 1 || locks["/trunk/README.txt"] == nil {
		t.Fatalf("locks = %v, error = %v", locks, err)
	}
}

func writeTestLock(t *testing.T, filesystem *FS, lock svn.Lock) {
	t.Helper()
	digest := md5.Sum([]byte(lock.Path))
	name := hex.EncodeToString(digest[:])
	directory := filepath.Join(filesystem.path, "db", "locks", name[:3])
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	properties := svn.Props{
		"path":           []byte(lock.Path),
		"token":          []byte(lock.Token),
		"owner":          []byte(lock.Owner),
		"comment":        []byte(lock.Comment),
		"is_dav_comment": []byte("1"),
		"creation_date":  []byte(svn.FormatDate(lock.CreationDate)),
	}
	var data bytes.Buffer
	if err := hashfile.Write(&data, properties); err != nil {
		t.Fatal(err)
	}
	dirty := make(map[string][]string)
	scheduleLockAncestors(dirty, lock.Path, name)
	if err := filesystem.applyLockIndexUpdates(dirty, true, filesystem.lockReferencePerm()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, name), data.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLowLevelParserGoldens(t *testing.T) {
	t.Parallel()
	if id, err := ParseID("1.0.r2/3"); err != nil || id.String() != "1.0.r2/3" {
		t.Fatalf("ID = %v, error = %v", id, err)
	}
	if header, err := parseRepresentationHeader([]byte("DELTA 1 2 3")); err != nil || header.base == nil || header.base.Revision != 1 || header.base.Item != 2 || header.base.Length != 3 {
		t.Fatalf("header = %+v, error = %v", header, err)
	}
	directory := []byte("K 4\nname\nV 13\nfile 1.0.r2/3\nEND\nPROPS-END\n")
	if entries, err := parseDirectoryEntries(directory); err != nil || entries["name"].kind != svn.NodeFile {
		t.Fatalf("entries = %v, error = %v", entries, err)
	}
}

func TestFNV1a32x4Reader(t *testing.T) {
	t.Parallel()
	for length := 0; length < 200000; length = length*2 + 1 {
		data := bytes.Repeat([]byte{0, 1, 2, 3, 4, 5, 6}, (length+6)/7)[:length]
		got, err := fnv1a32x4Reader(bytes.NewReader(data), 0, int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		if want := fnv1a32x4(data); got != want {
			t.Fatalf("length %d: checksum %08x, want %08x", length, got, want)
		}
	}
	if _, err := fnv1a32x4Reader(bytes.NewReader(nil), -1, 4); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("negative offset err = %v, want ErrFSCorrupt", err)
	}
	if _, err := fnv1a32x4Reader(bytes.NewReader(nil), 0, -1); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("negative size err = %v, want ErrFSCorrupt", err)
	}
}

func TestPhysicalTrailerAndFooterBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp, err := os.CreateTemp(t.TempDir(), "rev-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tmp.Close() }()

	// Negative or out-of-span physical trailer offsets must fail closed.
	for _, trailer := range []string{"-1 0\n", "0 999\n"} {
		if truncErr := tmp.Truncate(0); truncErr != nil {
			t.Fatal(truncErr)
		}
		if _, writeErr := tmp.WriteAt([]byte("pad\n"+trailer), 0); writeErr != nil {
			t.Fatal(writeErr)
		}
		size := int64(len("pad\n" + trailer))
		rf := &revisionFile{reader: tmp, size: size, start: 0, end: size}
		if _, _, trailerErr := rf.physicalTrailer(ctx); !errors.Is(trailerErr, svn.ErrFSCorrupt) {
			t.Fatalf("trailer %q err = %v, want ErrFSCorrupt", trailer, trailerErr)
		}
	}

	// Single-pread readFooter matches parseLogicalFooter on valid logical footers.
	const footerText = "10 0123456789abcdef0123456789abcdef 20 fedcba9876543210fedcba9876543210"
	raw := append(bytes.Repeat([]byte("x"), 32), footerText...)
	raw = append(raw, byte(len(footerText)))
	got, err := readFooter(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	want, err := parseLogicalFooter(raw)
	if err != nil || got != want {
		t.Fatalf("readFooter = %+v, want %+v (err=%v)", got, want, err)
	}
}

func TestLogicalIndexCacheIsBounded(t *testing.T) {
	t.Parallel()
	cache := readCache[string, int]{budget: 2}
	cache.put("one", 0, 1)
	cache.put("two", 0, 1)
	if _, found := cache.get("one"); !found {
		t.Fatal("first cache entry is missing")
	}
	cache.put("three", 0, 1)
	if _, found := cache.get("two"); found {
		t.Fatal("least recently used entry was retained")
	}
	if cache.entryCount() != 2 {
		t.Fatalf("cache size = %d", cache.entryCount())
	}
}

func FuzzLowLevelParsers(f *testing.F) {
	f.Add([]byte("1.0.r2/3"))
	f.Add([]byte("DELTA 1 2 3"))
	f.Add([]byte("id: 0.0.r0/2\ntype: dir\ncount: 0\ncpath: /\n\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseID(string(data))
		_, _ = parseFormat(data)
		_, _ = parseNodeRevision(data)
		_, _ = readRepresentationBytes(data, false)
		_, _ = parseRepresentationHeader(data)
		_, _ = parseChanges(data)
		_, _ = parseDirectoryEntries(data)
		_, _ = parseLogicalFooter(data)
		_ = verifyIndexes(t.Context(), bytes.NewReader(data), int64(len(data)), 0, 1)
	})
}
