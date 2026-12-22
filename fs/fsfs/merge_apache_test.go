package fsfs

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestApachePermanentIDs(t *testing.T) {
	ctx := t.Context()
	fs := concurrentRepo(t)
	// The tree is flat; only the copy retains an earlier node ID.
	want := map[string][2]string{"/": {}, "/copy": {"10", "12"}}
	for rev := svn.Revnum(1); rev <= 12; rev++ {
		txn, err := fs.BeginTxn(ctx, rev-1)
		if err != nil {
			t.Fatal(err)
		}
		root, err := txn.Root(ctx)
		if err != nil {
			t.Fatal(err)
		}
		path := fmt.Sprintf("/file%d", rev)
		want[path] = [2]string{fmt.Sprint(rev), ""}
		if err := root.MakeFile(ctx, path); err != nil {
			t.Fatal(err)
		}
		if rev == 12 {
			if err := root.Copy(ctx, 10, "/file10", "/copy"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := txn.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	head, err := fs.RevisionRoot(ctx, 12)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]string)
	for path, suffixes := range want {
		node, err := head.(*Root).nodeAt(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		ids[path] = node.ID.String()
		for i, part := range []string{node.ID.Node, node.ID.Copy} {
			_, suffix, _ := strings.Cut(part, "-")
			if suffix != suffixes[i] {
				t.Errorf("%s: ID part %q, want revision suffix %q", path, part, suffixes[i])
			}
		}
	}
	t.Run("svnlook", func(t *testing.T) {
		if _, err := exec.LookPath("svnlook"); err != nil {
			t.Skip("svnlook not on PATH")
		}
		out, err := exec.Command("svnlook", "tree", "--show-ids", "--full-paths", fs.Path()).CombinedOutput()
		if err != nil {
			t.Fatalf("svnlook: %v\n%s", err, out)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			path, id, ok := strings.Cut(line, " <")
			path = "/" + strings.TrimPrefix(path, "/")
			if !ok || id != ids[path]+">" {
				t.Errorf("svnlook: %q, Go ID %q", line, ids[path])
			}
			delete(ids, path)
		}
		if len(ids) != 0 {
			t.Errorf("missing from svnlook: %v", ids)
		}
	})
}

func TestMergeApacheRevision(t *testing.T) {
	for _, tool := range []string{"svnadmin", "svn"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not on PATH")
		}
	}
	ctx := context.Background()
	for _, tc := range []struct{ name, local, other string }{
		{"directory", "/go", "/other"},
		{"mixed-history", "/go", "/other"},
		{"file", "/go", "/other"},
		{"property", "/go", "/"},
		{"sibling", "/left/go", "/right/other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(tool string, args ...string) {
				t.Helper()
				if out, err := exec.Command(tool, args...).CombinedOutput(); err != nil {
					t.Fatalf("%s %v: %v\n%s", tool, args, err, out)
				}
			}
			dir := t.TempDir()
			repo := filepath.Join(dir, "repo")
			baseURL := (&url.URL{Scheme: "file", Path: filepath.ToSlash(repo)}).String()
			run("svnadmin", "create", repo)
			if tc.name == "sibling" {
				run("svn", "mkdir", "-m", "seed", baseURL+"/left", baseURL+"/right")
			}
			fs, err := Open(ctx, repo)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "mixed-history" {
				// r10 is the first revision whose base-36 and decimal spellings differ.
				for rev := svn.Revnum(1); rev <= 10; rev++ {
					seed, beginTxnErr := fs.BeginTxn(ctx, rev-1)
					if beginTxnErr != nil {
						t.Fatal(beginTxnErr)
					}
					if rev == 10 {
						r, rootErr := seed.Root(ctx)
						if rootErr != nil {
							t.Fatal(rootErr)
						}
						if mkdirErr := r.MakeDir(ctx, "/seed"); mkdirErr != nil {
							t.Fatal(mkdirErr)
						}
					}
					if _, commitErr := seed.Commit(ctx, nil, false); commitErr != nil {
						t.Fatal(commitErr)
					}
				}
			}
			base, err := fs.YoungestRevision(ctx)
			if err != nil {
				t.Fatal(err)
			}
			txn, err := fs.BeginTxn(ctx, base)
			if err != nil {
				t.Fatal(err)
			}
			root, err := txn.Root(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if makeFileErr := root.MakeFile(ctx, tc.local); makeFileErr != nil {
				t.Fatal(makeFileErr)
			}
			if applyTextErr := root.ApplyText(ctx, tc.local, strings.NewReader("Go")); applyTextErr != nil {
				t.Fatal(applyTextErr)
			}
			switch tc.name {
			case "file":
				file := filepath.Join(dir, "file")
				if writeErr := os.WriteFile(file, []byte("Apache"), 0o600); writeErr != nil {
					t.Fatal(writeErr)
				}
				run("svn", "import", "-m", "x", file, baseURL+tc.other)
			case "property":
				wc := filepath.Join(dir, "wc")
				run("svn", "checkout", baseURL, wc)
				run("svn", "propset", "test:root", "Apache", wc)
				run("svn", "commit", "-m", "x", wc)
			default:
				run("svn", "mkdir", "-m", "x", baseURL+tc.other)
			}
			if _, commitErr := txn.Commit(ctx, nil, false); commitErr != nil {
				t.Fatal(commitErr)
			}
			youngest, err := fs.YoungestRevision(ctx)
			if err != nil || youngest != base+2 {
				t.Fatalf("youngest = %d, want %d: %v", youngest, base+2, err)
			}
			head, err := fs.RevisionRoot(ctx, youngest)
			if err != nil {
				t.Fatal(err)
			}
			checkFile := func(path, want string) {
				t.Helper()
				var buf strings.Builder
				if err := head.FileContents(ctx, path, &buf); err != nil || buf.String() != want {
					t.Fatalf("%s = %q, want %q: %v", path, buf.String(), want, err)
				}
			}
			checkFile(tc.local, "Go")
			switch tc.name {
			case "file":
				checkFile(tc.other, "Apache")
			case "property":
				if props, err := head.NodeProps(ctx, "/"); err != nil || string(props["test:root"]) != "Apache" {
					t.Fatalf("root props = %v: %v", props, err)
				}
			default:
				if kind, err := head.CheckPath(ctx, tc.other); err != nil || kind != svn.NodeDir {
					t.Fatalf("%s = %s: %v", tc.other, kind, err)
				}
			}
			run("svnadmin", "verify", "-q", repo)
		})
	}
}
