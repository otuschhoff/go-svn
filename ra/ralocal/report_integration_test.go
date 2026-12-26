//go:build integration

package ralocal

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

// TestReportsSvnserve compares ra_local's report/replay delta.Editor callbacks
// against Apache svnserve across fixture dumps and authz rules. Callback order
// is canonicalized via canonicalizeReportTrace because APR hash iteration on
// Ubuntu (svnserve 1.14) vs macOS (svnserve 1.15) emits properties and sibling
// entries in different valid delta.Editor orders.
func TestReportsSvnserve(t *testing.T) {
	admin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	serve := testutil.RequireTool(t, "svnserve", "GOSVN_SVNSERVE")
	dumps, err := filepath.Glob("../../testdata/repos/*.dump")
	if err != nil || len(dumps) == 0 {
		t.Fatalf("fixture dumps: %v", err)
	}
	for _, fixture := range append(dumps, "history", "tree") {
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "repo")
			runCommand(t, base, admin, "create", dir)
			load := historyLoader(t, admin, dir)
			switch fixture {
			case "history":
				buildHistory(t, base, dir, load)
			case "tree":
				buildReportTree(t, base, dir)
			default:
				data, err := os.ReadFile(fixture) //nolint:gosec // integration test fixture dump path
				if err != nil {
					t.Fatal(err)
				}
				load(data)
			}
			server := servers.StartSvnserve(t, base, servers.SvnserveOptions{Path: serve})
			defer server.Close()
			open := func(url string) ra.Session {
				s, _, err := ra.Open(t.Context(), url, nil)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			apache := open(server.URL + "repo")
			defer func() { _ = apache.Close() }()
			local := open(fileURL(dir))
			defer func() { _ = local.Close() }()
			bases := compareReports(t, apache, local, fixture, nil)
			t.Run("authz", func(t *testing.T) {
				const rules = `[repo:/]
* = r
[repo:/trunk]
* =
[repo:/trunk/link]
* = r
[repo:/gone]
* =
[repo:/branch/f]
* =
alice = r
[repo:/branch/gone]
* =
[repo:/branches/feature/moved.txt]
* =
`
				authzOracle(t, base, dir, "", rules, func(t *testing.T, local, remote ra.Session) {
					compareReports(t, remote, local, fixture, bases)
				})
			})
		})
	}
}

func buildReportTree(t *testing.T, base, dir string) {
	for name, contents := range map[string]string{"a": "first\n", "b": "second\n", "link": "link f"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(args ...string) {
		runCommand(t, base, "svnmucc", append([]string{"-U", fileURL(dir), "-m", args[0]}, args...)...)
	}
	commit("mkdir", "trunk", "put", "a", "trunk/f", "put", "a", "trunk/gone", "put", "link", "trunk/link", "propset", "svn:special", "*", "trunk/link")
	commit("cp", "1", "trunk", "branch", "put", "b", "branch/f", "propset", "test:p", "v", "branch", "put", "b", "trunk/f")
	commit("rm", "trunk/gone", "rm", "trunk/f", "cp", "1", "trunk/f", "trunk/f", "cp", "2", "branch/f", "trunk/copy", "propset", "test:file", "value", "trunk/copy", "propdel", "test:p", "branch")
}

// Index pristine bytes by the base MD5 passed to apply_textdelta. A switched
// file or a child of a copied directory need not exist at its editor path.
func reportBases(t *testing.T, s ra.Session, head svn.Revnum) map[string][]byte {
	bases := map[string][]byte{}
	var visit func(string, svn.Revnum)
	visit = func(dir string, r svn.Revnum) {
		entries, _, _, err := s.GetDir(t.Context(), dir, r, svn.DirentKind)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := path.Join(dir, entry.Path)
			if entry.Kind == svn.NodeDir {
				visit(name, r)
				continue
			}
			var buf bytes.Buffer
			if _, _, err := s.GetFile(t.Context(), name, r, &buf, true); err != nil {
				t.Fatal(err)
			}
			bases[fmt.Sprintf("%x", md5.Sum(buf.Bytes()))] = buf.Bytes()
		}
	}
	for r := svn.Revnum(1); r <= head; r++ {
		visit("", r)
	}
	return bases
}

func compareReports(t *testing.T, apache, local ra.Session, fixture string, pristine map[string][]byte) map[string][]byte {
	ctx := t.Context()
	head, err := apache.LatestRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Warm svnserve's property cache before comparing exact callback order.
	// libsvn_fs_fs/cached_data.c: svn_fs_fs__get_proplist uses apr_hash_make
	// on a miss; temp_serializer.c: svn_fs_fs__deserialize_properties uses
	// svn_hash__make (stable buckets) on a hit.
	bases := reportBases(t, apache, head)
	// A switched delta may use a WC base no longer readable under the ACL.
	maps.Copy(bases, pristine)
	check := func(t *testing.T, args string, drive func(ra.Session, *reportTrace) error) {
		run := func(s ra.Session) []string {
			e := &reportTrace{bases: bases}
			if err := drive(s, e); err != nil {
				if code, ok := svn.ErrorCode(err); ok {
					e.log("error %d", code)
				} else {
					t.Errorf("%s %s: %v", args, s.URL(), err)
					e.log("error %v", err)
				}
			}
			return e.calls
		}
		want, got := canonicalizeReportTrace(run(apache)), canonicalizeReportTrace(run(local))
		if slices.Equal(want, got) {
			return
		}
		t.Errorf("%s %s diverged:\n%s", filepath.Base(fixture), args, testutil.DiffLines("apache", strings.Join(want, "\n"), "ralocal", strings.Join(got, "\n")))
	}
	branch := "/branches"
	if fixture == "history" || fixture == "tree" {
		branch = "/branch"
	}
	if fixture == "../../testdata/repos/copies.dump" || fixture == "../../testdata/repos/mergeinfo.dump" {
		branch = "/branches/feature"
	}
	flags := []bool{false, true}
	for _, method := range []string{"DoUpdate", "DoSwitch", "DoStatus", "DoDiff"} {
		t.Run(method, func(t *testing.T) {
			report := func(depth svn.Depth, copyfrom, ignore, text bool, base svn.Revnum, mode string) {
				dest := ""
				if method == "DoSwitch" || method == "DoDiff" {
					dest = branch
				}
				target := ""
				if mode == "denied" {
					if method == "DoUpdate" {
						target = "trunk"
					} else {
						dest = "/trunk"
					}
				}
				if mode == "denied-anchor" && method == "DoUpdate" {
					// The file passes update's must_have_access, but its parent is unreadable.
					target = "link"
				}
				args := fmt.Sprintf("%s r%d vs=%q depth=%s copy=%t ignore=%t text=%t base=%d %s", method, head, dest, depth, copyfrom, ignore, text, base, mode)
				check(t, args, func(s ra.Session, e *reportTrace) error {
					if mode == "denied-anchor" {
						root := s.URL()
						if err := s.Reparent(ctx, root+"/trunk"); err != nil {
							t.Fatal(err)
						}
						defer func() {
							if err := s.Reparent(ctx, root); err != nil {
								t.Fatal(err)
							}
						}()
					}
					var p ra.Reporter
					var err error
					switch method {
					case "DoUpdate":
						p, err = s.DoUpdate(ctx, head, target, depth, copyfrom, ignore, e)
					case "DoSwitch":
						p, err = s.DoSwitch(ctx, head, "", depth, s.URL()+dest, copyfrom, ignore, e)
					case "DoStatus":
						p, err = s.DoStatus(ctx, "", head, depth, e)
					case "DoDiff":
						p, err = s.DoDiff(ctx, head, "", depth, ignore, text, s.URL()+dest, e)
					}
					if mode == "denied" && method == "DoUpdate" && !errors.Is(err, svn.ErrRANotAuthorized) {
						t.Errorf("%s update target: got %v, want RA_NOT_AUTHORIZED", s.URL(), err)
					}
					if err != nil {
						return err
					}
					err = p.SetPath(ctx, "", base, svn.DepthInfinity, mode == "start-empty", "")
					if err == nil && mode == "mixed" {
						err = p.LinkPath(ctx, "branch", s.URL()+"/trunk", 1, svn.DepthInfinity, false, "")
						if err == nil {
							err = p.SetPath(ctx, "trunk/f", 1, svn.DepthInfinity, false, "opaquelocktoken:stale")
						}
						if err == nil {
							err = p.DeletePath(ctx, "trunk/link")
						}
					}
					if err != nil {
						_ = p.AbortReport(ctx)
						return err
					}
					err = p.FinishReport(ctx)
					if (mode == "denied" || mode == "denied-anchor") && !errors.Is(err, svn.ErrAuthzRootUnreadable) {
						t.Errorf("%s report root: got %v, want AUTHZ_ROOT_UNREADABLE", s.URL(), err)
					}
					return err
				})
			}
			for _, depth := range []svn.Depth{svn.DepthEmpty, svn.DepthFiles, svn.DepthImmediates, svn.DepthInfinity} {
				for _, ignore := range flags {
					for _, option := range flags {
						switch method {
						case "DoStatus":
							if !ignore && !option {
								report(depth, false, false, false, 1, "set")
							}
						case "DoDiff":
							report(depth, false, ignore, option, 1, "set")
						default:
							report(depth, option, ignore, true, 1, "set")
						}
					}
				}
			}
			report(svn.DepthInfinity, false, false, method != "DoStatus", head, "start-empty")
			if pristine != nil && method != "DoStatus" {
				report(svn.DepthInfinity, false, false, true, 1, "denied")
			}
			if fixture == "tree" {
				if pristine != nil && (method == "DoStatus" || method == "DoUpdate") {
					report(svn.DepthInfinity, false, false, method == "DoUpdate", 1, "denied-anchor")
				}
				report(svn.DepthInfinity, false, false, method != "DoStatus", 2, "mixed")
			}
		})
	}
	t.Run("Replay", func(t *testing.T) {
		for _, send := range flags {
			for r := svn.Revnum(1); r <= head; r++ {
				for _, low := range []svn.Revnum{0, r} {
					check(t, fmt.Sprintf("Replay r%d low=%d send=%t", r, low, send), func(s ra.Session, e *reportTrace) error { return s.Replay(ctx, r, low, send, e) })
				}
			}
		}
	})
	t.Run("ReplayRange", func(t *testing.T) {
		for _, send := range flags {
			for _, low := range []svn.Revnum{0, 2} {
				start := max(1, low)
				check(t, fmt.Sprintf("ReplayRange %d:%d low=%d send=%t", start, head, low, send), func(s ra.Session, e *reportTrace) error {
					return s.ReplayRange(ctx, start, head, low, send, func(r svn.Revnum, p svn.Props) (delta.Editor, error) { e.log("begin %d %#v", r, p); return e, nil }, func(r svn.Revnum, p svn.Props, _ delta.Editor) error { e.log("finish %d %#v", r, p); return nil })
				})
			}
		}
	})
	return bases
}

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
