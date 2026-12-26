package fsfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"testing/iotest"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestProtoStorage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := concurrentRepo(t)
	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer abortTestTxn(t, txn)
	r, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := txn.(*Transaction).protorevPath()
	if err = r.MakeFile(ctx, "/a"); err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("a"), 65536)
	if err = r.ApplyText(ctx, "/a", bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	data := testutil.ReadFile(t, p)
	if !bytes.HasPrefix(data, []byte("DELTA\nSVN\x02")) || len(data) >= len(content)/2 {
		t.Errorf("not compressed: %q, %d bytes", data[:min(10, len(data))], len(data))
	}
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.MakeFile(ctx, "/b"); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() {
		t.Error("unrelated edit rewrote protorev")
	}
	if err = r.ApplyText(ctx, "/b", bytes.NewReader([]byte("second"))); err != nil {
		t.Fatal(err)
	}
	if err = r.Delete(ctx, "/a"); err != nil {
		t.Fatal(err)
	}
	if look, err := exec.LookPath("svnlook"); err == nil {
		out, err := svnCommand(t, look, "cat", "-t", txn.Name(), f.path, "b").CombinedOutput()
		if err != nil || string(out) != "second" {
			t.Fatalf("live second rep: %v: %q", err, out)
		}
		out, err = svnCommand(t, look, "changed", "-t", txn.Name(), f.path).CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte(" b\n")) || bytes.Contains(out, []byte(" a\n")) {
			t.Fatalf("live changes: %v: %q", err, out)
		}
	}
}

func TestInterruptedProtoWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := concurrentRepo(t)
	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer abortTestTxn(t, txn)
	r, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.MakeFile(ctx, "/a"); err != nil {
		t.Fatal(err)
	}
	if err = r.ApplyText(ctx, "/a", bytes.NewReader([]byte("old"))); err != nil {
		t.Fatal(err)
	}
	tr := txn.(*Transaction)
	before := tr.protoSize
	err = r.ApplyText(ctx, "/a", io.MultiReader(bytes.NewReader(make([]byte, 150000)), iotest.ErrReader(io.ErrUnexpectedEOF)))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated input: %v", err)
	}
	info, err := os.Stat(tr.protorevPath())
	if err != nil || info.Size() != before {
		t.Fatalf("partial append: %v %v", info, err)
	}
	var got bytes.Buffer
	if err = r.FileContents(ctx, "/a", &got); err != nil || got.String() != "old" {
		t.Fatalf("%v: %q", err, got.Bytes())
	}
}

func TestStorageConfig(t *testing.T) {
	t.Parallel()
	for _, linear := range []int{1, 3, 16} {
		t.Run(strconv.Itoa(linear), func(t *testing.T) {
			f := concurrentRepo(t)
			conf := fmt.Sprintf("[deltification]\ncompression-level = 0\nmax-deltification-walk = 2\nmax-linear-deltification = %d\nenable-dir-deltification = no\nenable-props-deltification = no\n", linear)
			if err := os.WriteFile(filepath.Join(f.path, "db", "fsfs.conf"), []byte(conf), 0o644); err != nil {
				t.Fatal(err)
			}
			f, err := Open(t.Context(), f.path)
			if err != nil {
				t.Fatal(err)
			}
			for rev := svn.Revnum(1); rev <= 5; rev++ {
				tx, err := f.BeginTxn(t.Context(), rev-1)
				if err != nil {
					t.Fatal(err)
				}
				root, err := tx.Root(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if rev == 1 {
					if err = root.MakeFile(t.Context(), "/f"); err != nil {
						t.Fatal(err)
					}
				}
				data := bytes.Repeat([]byte{byte(rev)}, 1024)
				if err = root.ApplyText(t.Context(), "/f", bytes.NewReader(data)); err != nil {
					t.Fatal(err)
				}
				if err = root.ChangeNodeProp(t.Context(), "/f", "prop", data); err != nil {
					t.Fatal(err)
				}
				if _, err = tx.Commit(t.Context(), nil, false); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(f.unpackedRevisionPath(rev))
				if err != nil {
					t.Fatal(err)
				}
				header, body, _ := bytes.Cut(raw, []byte("\n"))
				if !bytes.HasPrefix(body, []byte("SVN\x01")) || bytes.Count(body, []byte("PLAIN\n")) != 2 {
					t.Fatalf("r%d: wrong encoding", rev)
				}
				if rev == 5 && string(header) != "DELTA" {
					t.Errorf("walk limit: %q", header)
				}
				if rev == 3 {
					want := "DELTA 2 "
					if linear == 1 {
						want = "DELTA 1 "
					}
					if !bytes.HasPrefix(header, []byte(want)) {
						t.Errorf("skip base: %q, want %q", header, want)
					}
				}
			}
		})
	}
}

type zeroStream struct {
	sample func()
	n      int
}

func (z *zeroStream) Read(p []byte) (int, error) {
	z.n++
	if z.n%100 == 0 {
		z.sample()
	}
	clear(p)
	return len(p), nil
}

func TestStorageScale(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("large commits")
	}
	for _, tc := range []struct{ files, size int }{{10000, 64 << 10}, {1, 1 << 30}} {
		t.Run(fmt.Sprintf("%dx%d", tc.files, tc.size), func(t *testing.T) {
			ctx := t.Context()
			f, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{Compression: CompressionNone})
			if err != nil {
				t.Fatal(err)
			}
			txn, err := f.BeginTxn(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			root, err := txn.Root(ctx)
			if err != nil {
				t.Fatal(err)
			}
			tr := txn.(*Transaction)
			// On Windows os.Stat resolves the file ID lazily, after commit moved the path.
			proto, err := os.Open(tr.protorevPath())
			if err != nil {
				t.Fatal(err)
			}
			initial, err := proto.Stat()
			if closeErr := proto.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			runtime.GC()
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			start := mem.HeapAlloc
			peak := start
			sample := func() { runtime.ReadMemStats(&mem); peak = max(peak, mem.HeapAlloc) }
			zeros := &zeroStream{sample: sample}
			started := time.Now()
			for i := range tc.files {
				name := fmt.Sprintf("/file-%05d", i)
				if err = root.MakeFile(ctx, name); err != nil {
					t.Fatal(err)
				}
				// Keep each payload distinct so rep sharing cannot hide a short write.
				data := io.MultiReader(bytes.NewBufferString(name), io.LimitReader(zeros, int64(tc.size-len(name))))
				if err = root.ApplyText(ctx, name, data); err != nil {
					t.Fatal(err)
				}
				if i%100 == 0 {
					sample()
				}
			}
			want := int64(tc.files) * int64(tc.size)
			if tr.protoSize < want || tr.protoSize > want+want/100 {
				t.Fatalf("wrote %d for %d bytes", tr.protoSize, want)
			}
			if _, err = txn.Commit(ctx, nil, false); err != nil {
				t.Fatal(err)
			}
			sample()
			t.Logf("elapsed=%s proto=%d peak heap growth=%d", time.Since(started), tr.protoSize, peak-start)
			if peak-start > 128<<20 {
				t.Errorf("heap growth %d", peak-start)
			}
			final, err := os.Stat(f.unpackedRevisionPath(1))
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(initial, final) {
				t.Fatal("protorev replaced rather than appended")
			}
			if admin, err := exec.LookPath("svnadmin"); err == nil {
				if out, err := svnCommand(t, admin, "verify", "-q", f.path).CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			}
		})
	}
}
