//go:build integration

package svnproto

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

func reportFixture(t *testing.T, user string) (string, string) {
	t.Helper()
	t.Setenv("LC_ALL", "C")
	s := newServer(t)
	base := s.Locator.Root
	dir := filepath.Join(base, "repo")
	buildReportTree(t, base, dir)
	if user != "" {
		config := "anon-access = read\nauth-access = none\n"
		if user == "alice" {
			config = private
		}
		configure(t, s, config+"authz-db = authz\n", "[users]\nalice = password\n")
		if err := os.WriteFile(filepath.Join(dir, "conf", "authz"), []byte(`[repo:/]
* = r
[repo:/trunk]
* =
[repo:/trunk/link]
* = r
[repo:/branch/f]
* =
alice = r
[repo:/branch/sub]
* =
`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return readServers(t, s)
}

// Adapted from ra/ralocal/report_integration_test.go, with a nested subtree and multi-window file.
func buildReportTree(t *testing.T, base, dir string) {
	for name, contents := range map[string]string{"a": "first\n", "b": "second\n", "link": "link f"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(args ...string) {
		u, err := svnpath.DirentToFileURL(dir)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "svnmucc", append([]string{"-U", u, "-m", args[0]}, args...)...) //nolint:gosec // integration test invokes local svnmucc
		cmd.Dir = base
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "large"), bytes.Repeat([]byte("0123456789\x00"), 120000), 0o600); err != nil {
		t.Fatal(err)
	}
	commit("mkdir", "trunk", "mkdir", "trunk/sub", "put", "a", "trunk/sub/nested", "put", "a", "trunk/f", "put", "a", "trunk/gone", "put", "link", "trunk/link", "propset", "svn:special", "*", "trunk/link")
	commit("cp", "1", "trunk", "branch", "put", "b", "branch/f", "propset", "test:p", "v", "branch", "put", "b", "trunk/f")
	commit("rm", "trunk/gone", "rm", "trunk/f", "cp", "1", "trunk/f", "trunk/f", "cp", "2", "branch/f", "trunk/copy", "propset", "test:file", "value", "trunk/copy", "propdel", "test:p", "branch", "put", "large", "large")
}

func TestApacheReports(t *testing.T) {
	for _, user := range []string{"", "anonymous", "alice"} {
		t.Run("access-"+user, func(t *testing.T) {
			a, b := reportFixture(t, user)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			open := func(root string) ra.Session {
				if user == "alice" {
					root = strings.Replace(root, "svn://", "svn://alice:password@", 1)
				}
				s, _, err := ra.Open(ctx, root, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				return s
			}
			apache, local := open(a), open(b)
			bases := map[string][]byte{}
			for _, v := range []string{"first\n", "second\n", "link f", ""} {
				bases[fmt.Sprintf("%x", md5.Sum([]byte(v)))] = []byte(v)
			}
			for _, method := range []string{"update", "switch", "status", "diff"} {
				t.Run(method, func(t *testing.T) {
					check := func(depth svn.Depth, option, ignore bool, mode string) {
						t.Helper()
						run := func(s ra.Session, root string) []string {
							e := &reportTrace{bases: bases}
							dest := root + "/branch"
							target := ""
							if mode == "denied" {
								dest = root + "/trunk"
								target = "trunk"
							}
							if mode == "anchor" {
								if err := s.Reparent(ctx, root+"/trunk"); err != nil {
									t.Fatal(err)
								}
								defer func() {
									if err := s.Reparent(ctx, root); err != nil {
										t.Fatal(err)
									}
								}()
								if method == "update" {
									target = "link"
								}
							}
							var p ra.Reporter
							var err error
							switch method {
							case "update":
								p, err = s.DoUpdate(ctx, 3, target, depth, option, ignore, e)
							case "switch":
								p, err = s.DoSwitch(ctx, 3, "", depth, dest, option, ignore, e)
							case "status":
								p, err = s.DoStatus(ctx, "", 3, depth, e)
							case "diff":
								p, err = s.DoDiff(ctx, 3, "", depth, ignore, option, dest, e)
							}
							if err == nil {
								err = driveReport(ctx, t, p, root, mode)
							}
							var want error
							if mode == "denied" || mode == "anchor" {
								want = svn.ErrAuthzRootUnreadable
							}
							if mode == "denied" && method == "update" {
								want = svn.ErrRANotAuthorized
							}
							if !errors.Is(err, want) {
								t.Fatalf("%s %s: %v, want %v", root, mode, err, want)
							}
							return e.calls
						}
						want, got := run(apache, a), run(local, b)
						if !slices.Equal(want, got) {
							i := 0
							for i < min(len(want), len(got)) && want[i] == got[i] {
								i++
							}
							t.Fatalf("%s %s option=%t ignore=%t call %d Apache %.200q Go %.200q", mode, depth, option, ignore, i, want[i:min(i+1, len(want))], got[i:min(i+1, len(got))])
						}
					}
					for _, depth := range []svn.Depth{svn.DepthEmpty, svn.DepthFiles, svn.DepthImmediates, svn.DepthInfinity} {
						check(depth, false, false, "set")
						if method != "status" {
							check(depth, true, true, "set")
						}
					}
					check(svn.DepthInfinity, true, false, "empty")
					check(svn.DepthInfinity, true, false, "mixed")
					if user != "" {
						if method != "status" {
							check(svn.DepthInfinity, false, false, "denied")
						}
						if method == "status" || method == "update" {
							check(svn.DepthInfinity, false, false, "anchor")
						}
					}
				})
			}
		})
	}
}

func TestApacheReportCLI(t *testing.T) {
	for _, user := range []string{"", "anonymous"} {
		t.Run("access-"+user, func(t *testing.T) {
			a, b := reportFixture(t, user)
			left, right := t.TempDir(), t.TempDir()
			run := func(command string) {
				t.Helper()
				invoke := func(root, dir string) string {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					args := strings.Fields(strings.ReplaceAll(command, "ROOT", root))
					cmd := exec.CommandContext(ctx, "svn", append(args, "--non-interactive", "--config-dir", filepath.Join(dir, "cfg"))...) //nolint:gosec // integration test invokes local svn
					cmd.Dir = dir
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("%s %s: %v %s", root, command, err, out)
					}
					result := strings.NewReplacer(root, "ROOT", dir, "DIR").Replace(string(out))
					if strings.HasPrefix(command, "status -u ") {
						// svn can print sibling status entries in either order.
						lines := strings.Split(result, "\n")
						slices.Sort(lines)
						return strings.Join(lines, "\n")
					}
					return result
				}
				if want, got := invoke(a, left), invoke(b, right); want != got {
					t.Fatalf("%s: Apache %q Go %q", command, want, got)
				}
			}
			check := func(name string) {
				t.Helper()
				if name != "export" {
					run("status -v " + name)
					run("proplist -v -R " + name)
				}
				files := func(dir string) map[string]string {
					tree := map[string]string{}
					err := filepath.WalkDir(filepath.Join(dir, name), func(p string, d os.DirEntry, err error) error {
						if err != nil {
							return err
						}
						if d.Name() == ".svn" {
							return filepath.SkipDir
						}
						var data string
						if d.Type()&os.ModeSymlink != 0 {
							data, err = os.Readlink(p)
						} else if !d.IsDir() {
							var content []byte
							content, err = os.ReadFile(p) //nolint:gosec // test working copy under t.TempDir()
							data = string(content)
						}
						tree[strings.TrimPrefix(p, dir)] = d.Type().String() + data
						return err
					})
					if err != nil {
						t.Fatal(err)
					}
					return tree
				}
				want, got := files(left), files(right)
				if len(want) != len(got) {
					t.Fatal("different tree sizes")
				}
				for path, v := range want {
					if got[path] != v {
						t.Fatalf("%s contents differ", path)
					}
				}
			}
			if user != "" {
				run("checkout ROOT/branch restricted")
				check("restricted")
				if _, err := os.Stat(filepath.Join(right, "restricted", "sub")); !os.IsNotExist(err) {
					t.Fatal("denied subtree visible")
				}
				return
			}
			run("checkout ROOT/trunk full")
			check("full")
			run("checkout --depth immediates ROOT/trunk wc")
			check("wc")
			run("update --set-depth infinity wc")
			check("wc")
			run("update -r 1 wc")
			check("wc")
			run("status -u wc")
			run("update -r 3 wc")
			check("wc")
			run("switch ROOT/branch wc")
			check("wc")
			run("diff -r 1:3 ROOT/trunk")
			run("diff --summarize -r 1:3 ROOT/trunk")
			run("export ROOT/trunk export")
			check("export")
		})
	}
}

func driveReport(ctx context.Context, t *testing.T, p ra.Reporter, root, mode string) error {
	t.Helper()
	if err := p.SetPath(ctx, "", 1, svn.DepthInfinity, mode == "empty", ""); err != nil {
		t.Fatal(err)
	}
	if mode == "mixed" {
		if err := p.LinkPath(ctx, "branch", root+"/trunk", 1, svn.DepthInfinity, false, ""); err != nil {
			t.Fatal(err)
		}
		if err := p.SetPath(ctx, "trunk/f", 1, svn.DepthInfinity, false, "opaquelocktoken:stale"); err != nil {
			t.Fatal(err)
		}
		if err := p.DeletePath(ctx, "trunk/link"); err != nil {
			t.Fatal(err)
		}
	}
	return p.FinishReport(ctx)
}

type rejectingEditor struct{ reportTrace }

func (*rejectingEditor) SetTargetRevision(context.Context, svn.Revnum) error {
	return svn.ErrCancelled
}

func TestGoReportClientAbort(t *testing.T) {
	_, root := reportFixture(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s, _, err := ra.Open(ctx, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	p, err := s.DoUpdate(ctx, 3, "", svn.DepthInfinity, false, false, &rejectingEditor{})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetPath(ctx, "", 0, svn.DepthInfinity, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := p.FinishReport(ctx); !errors.Is(err, svn.ErrCancelled) {
		t.Fatalf("finish report: %v", err)
	}
	if rev, err := s.LatestRevision(ctx); err != nil || rev != 3 {
		t.Fatalf("latest after abort: %d, %v", rev, err)
	}
}

func TestGoReportClient(t *testing.T) {
	_, root := reportFixture(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	c := client.New(nil)
	dest := filepath.Join(t.TempDir(), "wc")
	opts := wc.UpdateOptions{Depth: svn.DepthInfinity}
	if rev, err := c.Checkout(ctx, root+"/trunk", dest, 1, opts); err != nil || rev != 1 {
		t.Fatalf("checkout %d: %v", rev, err)
	}
	if rev, err := c.Update(ctx, dest, 2, opts); err != nil || rev != 2 {
		t.Fatalf("update %d: %v", rev, err)
	}
	if v, err := os.ReadFile(filepath.Join(dest, "f")); err != nil || string(v) != "second\n" { //nolint:gosec // test working copy under t.TempDir()
		t.Fatalf("updated %q: %v", v, err)
	}
}

// Same editor transcript as ra/ralocal/report_integration_test.go: normalize
// only svndiff window boundaries by reconstructing the exact target bytes.
type reportTrace struct {
	calls []string
	bases map[string][]byte
}
type traceDir struct {
	*reportTrace
	name string
}
type traceFile struct {
	*reportTrace
	name string
}

func (e *reportTrace) log(format string, args ...any) {
	e.calls = append(e.calls, fmt.Sprintf(format, args...))
}

func (e *reportTrace) SetTargetRevision(_ context.Context, r svn.Revnum) error {
	e.log("target %d", r)
	return nil
}

func (e *reportTrace) OpenRoot(_ context.Context, r svn.Revnum) (delta.DirEditor, error) {
	e.log("root %d", r)
	return &traceDir{e, ""}, nil
}
func (e *reportTrace) CloseEdit(context.Context) error { e.log("close-edit"); return nil }
func (e *reportTrace) AbortEdit(context.Context) error { e.log("abort-edit"); return nil }
func (d *traceDir) DeleteEntry(_ context.Context, p string, r svn.Revnum) error {
	d.log("delete %q %d", p, r)
	return nil
}

func (d *traceDir) AddDirectory(_ context.Context, p string, c *delta.CopySource) (delta.DirEditor, error) {
	d.log("add-dir %q %+v", p, c)
	return &traceDir{d.reportTrace, p}, nil
}

func (d *traceDir) OpenDirectory(_ context.Context, p string, r svn.Revnum) (delta.DirEditor, error) {
	d.log("open-dir %q %d", p, r)
	return &traceDir{d.reportTrace, p}, nil
}

func (d *traceDir) AbsentDirectory(_ context.Context, p string) error {
	d.log("absent-dir %q", p)
	return nil
}

func (d *traceDir) AbsentFile(_ context.Context, p string) error {
	d.log("absent-file %q", p)
	return nil
}

func (d *traceDir) AddFile(_ context.Context, p string, c *delta.CopySource) (delta.FileEditor, error) {
	d.log("add-file %q %+v", p, c)
	return &traceFile{d.reportTrace, p}, nil
}

func (d *traceDir) OpenFile(_ context.Context, p string, r svn.Revnum) (delta.FileEditor, error) {
	d.log("open-file %q %d", p, r)
	return &traceFile{d.reportTrace, p}, nil
}

func (d *traceDir) ChangeProp(_ context.Context, k string, v []byte) error {
	d.log("dir-prop %q %q %q nil=%t", d.name, k, v, v == nil)
	return nil
}
func (d *traceDir) Close(context.Context) error { d.log("close-dir %q", d.name); return nil }
func (f *traceFile) ChangeProp(_ context.Context, k string, v []byte) error {
	f.log("file-prop %q %q %q nil=%t", f.name, k, v, v == nil)
	return nil
}

func (f *traceFile) Close(_ context.Context, sum *svn.Checksum) error {
	f.log("close-file %q %v", f.name, sum)
	return nil
}

func (f *traceFile) ApplyTextDelta(_ context.Context, sum *svn.Checksum) (delta.WindowHandler, error) {
	f.log("apply %q %v", f.name, sum)
	var source []byte
	if sum != nil {
		var ok bool
		source, ok = f.bases[sum.Hex()]
		if !ok {
			return nil, fmt.Errorf("unknown base %s", sum)
		}
	}
	var buf bytes.Buffer
	// rasvn/editor_wire.go: applyTextDelta decodes svndiff chunks into windows;
	// compare the exact resulting bytes, not transport chunk/window boundaries.
	return delta.WindowHandlerFunc(func(w *delta.Window) error {
		if w == nil {
			f.log("contents %q %x %q", f.name, md5.Sum(buf.Bytes()), buf.Bytes())
			return nil
		}
		end := w.SourceOffset + int64(w.SourceLength)
		if w.SourceOffset < 0 || end > int64(len(source)) {
			return fmt.Errorf("invalid view %d:%d", w.SourceOffset, end)
		}
		data, err := delta.ApplyWindow(source[w.SourceOffset:end], *w)
		if err != nil {
			return err
		}
		buf.Write(data)
		return nil
	}), nil
}
