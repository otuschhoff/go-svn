package repos

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func loadDumpFixture(t *testing.T, repository *Repository, fixture string) {
	t.Helper()
	file, err := os.Open(fixture) //nolint:gosec // callers select checked-in dump fixtures from testdata/repos
	if err != nil {
		t.Fatal(err)
	}
	loadErr := repository.Load(context.Background(), file, LoadOptions{UUID: UUIDForce})
	if closeErr := file.Close(); closeErr != nil {
		t.Error(closeErr)
	}
	if loadErr != nil {
		t.Fatal(loadErr)
	}
}

func TestReadDumpRecord(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("\r\n\nNode-path: f\r\nContent-length: 2\r\n\r\nok\n"))
	record, err := readDumpRecord(reader)
	if err != nil || record.headers["Node-path"] != "f" || string(record.content) != "ok" {
		t.Fatalf("record = %+v, err = %v", record, err)
	}
	if _, err = readDumpRecord(reader); !errors.Is(err, io.EOF) {
		t.Fatalf("trailing separator: %v", err)
	}
	for input, code := range map[string]svn.Code{
		"Node-path: f":                   svn.ErrIncompleteData,
		"Node-path: f\nNode-path: g\n\n": svn.ErrMalformedFile,
		"Content-length: 2\n\nx":         svn.ErrIncompleteData,
	} {
		if _, err = readDumpRecord(bufio.NewReader(strings.NewReader(input))); !errors.Is(err, code) {
			t.Errorf("%q: got %v, want %v", input, err, code)
		}
	}
}

func TestLoadFixturesAllWritableFormats(t *testing.T) {
	svnadmin, err := exec.LookPath("svnadmin")
	if err != nil {
		t.Skip("svnadmin is not installed")
	}
	fixtures, err := filepath.Glob(filepath.Join("..", "testdata", "repos", "*.dump"))
	if err != nil || len(fixtures) == 0 {
		t.Fatalf("dump fixtures: %v, count %d", err, len(fixtures))
	}
	for _, format := range []int{6, 7, 8} {
		for _, fixture := range fixtures {
			t.Run(filepath.Base(fixture)+"-format"+strconv.Itoa(format), func(t *testing.T) {
				repositoryPath := filepath.Join(t.TempDir(), "repository")
				repository, err := Create(context.Background(), repositoryPath, CreateOptions{Format: format})
				if err != nil {
					t.Fatal(err)
				}
				loadDumpFixture(t, repository, fixture)
				verifyRepository(t, svnadmin, repositoryPath)
			})
		}
	}
}

func TestDumpLoadsWithSVNAdmin(t *testing.T) {
	svnadmin, err := exec.LookPath("svnadmin")
	if err != nil {
		t.Skip("svnadmin is not installed")
	}
	sourcePath := filepath.Join(t.TempDir(), "source")
	source, err := Create(context.Background(), sourcePath, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	loadDumpFixture(t, source, filepath.Join("..", "testdata", "repos", "basic.dump"))
	revisionZero, err := source.RevisionProps(context.Background(), 0)
	if err != nil || string(revisionZero["svn:date"]) != "2020-01-01T00:00:00.000000Z\n" {
		t.Fatalf("revision zero properties = %v, error = %v", revisionZero, err)
	}
	var fulltextDump bytes.Buffer
	if dumpErr := source.Dump(context.Background(), &fulltextDump, DumpOptions{}); dumpErr != nil {
		t.Fatal(dumpErr)
	}
	referenceDump, err := exec.Command(svnadmin, "dump", "--quiet", sourcePath).Output() //nolint:gosec // svnadmin from LookPath dumps the temporary fixture repository
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fulltextDump.Bytes(), referenceDump) {
		t.Fatalf("dump differs from svnadmin output\nGo dump:\n%s\nReference dump:\n%s", fulltextDump.Bytes(), referenceDump)
	}
	var rangeDump bytes.Buffer
	if dumpErr := source.Dump(context.Background(), &rangeDump, DumpOptions{StartRevision: 3, EndRevision: 3}); dumpErr != nil {
		t.Fatal(dumpErr)
	}
	rangeTargetPath := filepath.Join(t.TempDir(), "range-target")
	rangeTarget, err := Create(context.Background(), rangeTargetPath, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	if err := rangeTarget.Load(context.Background(), bytes.NewReader(rangeDump.Bytes()), LoadOptions{}); err != nil {
		t.Fatalf("load non-incremental range: %v", err)
	}
	verifyRepository(t, svnadmin, rangeTargetPath)
	for _, useDeltas := range []bool{false, true} {
		var dump bytes.Buffer
		if err := source.Dump(context.Background(), &dump, DumpOptions{UseDeltas: useDeltas}); err != nil {
			t.Fatal(err)
		}
		goTargetPath := filepath.Join(t.TempDir(), "go-target")
		goTarget, err := Create(context.Background(), goTargetPath, CreateOptions{Format: 8})
		if err != nil {
			t.Fatal(err)
		}
		if err := goTarget.Load(context.Background(), bytes.NewReader(dump.Bytes()), LoadOptions{UUID: UUIDForce}); err != nil {
			t.Fatalf("Go load (deltas=%t): %v", useDeltas, err)
		}
		verifyRepository(t, svnadmin, goTargetPath)
		targetPath := filepath.Join(t.TempDir(), "target")
		if output, err := exec.Command(svnadmin, "create", targetPath).CombinedOutput(); err != nil { //nolint:gosec // svnadmin from LookPath creates a target under t.TempDir()
			t.Fatalf("svnadmin create: %v\n%s", err, output)
		}
		command := exec.Command(svnadmin, "load", "--force-uuid", targetPath) //nolint:gosec // svnadmin from LookPath loads fixture data into the temporary target
		command.Stdin = bytes.NewReader(dump.Bytes())
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("svnadmin load (deltas=%t): %v\n%s\ndump:\n%s", useDeltas, err, output, dump.Bytes())
		}
		verifyRepository(t, svnadmin, targetPath)
	}
}
