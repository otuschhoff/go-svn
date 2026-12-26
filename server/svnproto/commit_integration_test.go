//go:build integration

package svnproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func commitRun(t *testing.T, dir, stdin, tool string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, args...) //nolint:gosec // integration test invokes local svn tool
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %v: %v: %s %s", tool, args, err, out, stderr.String())
	}
	return string(out)
}

func commitWrite(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(data), 0o700); err != nil {
		t.Fatal(err)
	}
}

func commitDump(t *testing.T) string {
	t.Setenv("LC_ALL", "C")
	root := newServer(t).Locator.Root
	u, err := svnpath.DirentToFileURL(filepath.Join(root, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	commitWrite(t, filepath.Join(root, "seed"), "original\n")
	commitRun(t, root, "", "svnmucc", "--username", "alice", "-m", "seed", "-U", u, "put", "seed", "f", "mkdir", "d")
	return commitRun(t, root, "", "svnadmin", "dump", "-q", "repo")
}

var commitDate = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d+Z`)

func compareCommits(t *testing.T, dump string, run func(root, dir string) string) {
	t.Helper()
	var want string
	for i := range 2 {
		s := newServer(t)
		dir := s.Locator.Root
		commitRun(t, dir, dump, "svnadmin", "load", "-q", "--force-uuid", "repo")
		configure(t, s, "anon-access = read\nauth-access = write\npassword-db = passwd\nauthz-db = authz\n", "[users]\nalice = secret\n")
		commitWrite(t, filepath.Join(dir, "repo/conf/authz"), "[repo:/]\n* = r\nalice = rw\n[repo:/denied]\nalice = r\n")
		var root string
		if i == 0 {
			a := servers.StartSvnserve(t, dir, servers.SvnserveOptions{})
			t.Cleanup(func() { a.Close() })
			root = a.URL + "repo"
		} else {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = s.Serve(l) }()
			t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
			root = "svn://" + l.Addr().String() + "/repo"
		}
		got := run(root, dir)
		if txns := commitRun(t, dir, "", "svnadmin", "lstxns", "repo"); txns != "" {
			t.Errorf("leftover txns: %s", txns)
		}
		got += "\n" + commitDate.ReplaceAllString(commitRun(t, dir, "", "svnadmin", "dump", "-q", "repo"), "DATE")
		if i == 0 {
			want = got
		} else if got != want {
			t.Errorf("Apache: %s\nGo: %s", want, got)
		}
	}
}

func commitSession(t *testing.T, root string) ra.Session {
	callbacks := &ra.Callbacks{Auth: auth.Baton{Prompt: auth.Prompt{Simple: func(context.Context, string, string, bool) (*auth.Credentials, error) {
		return &auth.Credentials{Username: "alice", Password: "secret"}, nil
	}}}}
	s, _, err := ra.Open(t.Context(), root, callbacks)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func commitFile(ctx context.Context, dir delta.DirEditor, name string, base svn.Revnum, text string) error {
	var file delta.FileEditor
	var err error
	if base.IsValid() {
		file, err = dir.OpenFile(ctx, name, base)
	} else {
		file, err = dir.AddFile(ctx, name, nil)
	}
	if err != nil {
		return err
	}
	if err = file.ChangeProp(ctx, "test:p", []byte("value")); err != nil {
		return err
	}
	h, err := file.ApplyTextDelta(ctx, nil)
	if err != nil {
		return err
	}
	if _, err = delta.SendContents([]byte(text), h); err != nil {
		return err
	}
	return file.Close(ctx, nil)
}

func commitResult(err error) string {
	if err == nil {
		return "ok"
	}
	// A pipelined failure may arrive during any client-side delta write.
	if remote, ok := errors.AsType[*svn.Error](err); ok {
		err = remote
	}
	code, _ := svn.ErrorCode(err)
	return fmt.Sprintf("%d: %s", code, err)
}

func TestApacheCommit(t *testing.T) {
	dump := commitDump(t)
	for _, op := range []string{"tree", "anonymous", "stale", "conflict", "denied", "pre-commit", "post-commit", "start-commit", "keep", "release", "abort"} {
		t.Run(op, func(t *testing.T) {
			compareCommits(t, dump, func(root, dir string) string {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				if op == "anonymous" {
					commitWrite(t, filepath.Join(dir, "repo/conf/svnserve.conf"), "[general]\nanon-access = write\n")
				}
				s := commitSession(t, root)
				var tokens map[string]string
				switch op {
				case "pre-commit", "post-commit":
					commitWrite(t, filepath.Join(dir, "repo/hooks", op), "#!/bin/sh\necho rejected >&2\nexit 1\n")
				case "start-commit":
					commitWrite(t, filepath.Join(dir, "repo/hooks", op), "#!/bin/sh\ntest \"$2:$3\" = alice:mergeinfo\n")
				case "keep", "release":
					commitRun(t, dir, "", "svn", "lock", "--non-interactive", "--config-dir", t.TempDir(), "--username", "alice", "--password", "secret", root+"/f")
					l, err := s.GetLock(ctx, "f")
					if err != nil || l == nil {
						t.Fatalf("lock: %v %v", l, err)
					}
					tokens = map[string]string{"f": l.Token}
				}
				var result strings.Builder
				edit := func(session ra.Session, text string, other func()) error {
					props := svn.Props{"svn:log": []byte(text), "test:rev": []byte("custom"), "svn:author": []byte("forged")}
					ed, err := session.GetCommitEditor(ctx, props, tokens, op == "keep", func(info *ra.CommitInfo) error {
						fmt.Fprintf(&result, "r%d %v %s %q\n", info.Revision, !info.Date.IsZero(), info.Author, info.PostCommitError)
						return nil
					})
					if err != nil {
						return err
					}
					defer func() { _ = ed.AbortEdit(ctx) }()
					d, err := ed.OpenRoot(ctx, 1)
					if err != nil {
						return err
					}
					if err = commitFile(ctx, d, "f", 1, text); err != nil {
						return err
					}
					if op == "tree" || op == "denied" {
						if err = commitTreeChanges(ctx, d, root, op == "denied"); err != nil {
							return err
						}
					}
					if err = d.Close(ctx); err != nil {
						return err
					}
					if op == "abort" {
						return ed.AbortEdit(ctx)
					}
					if other != nil {
						other()
					}
					return ed.CloseEdit(ctx)
				}
				var concurrent func()
				if op == "conflict" || op == "stale" {
					concurrent = func() {
						if err := edit(commitSession(t, root), "winner", nil); err != nil {
							t.Fatal(err)
						}
					}
					if op == "stale" {
						concurrent()
						concurrent = nil
					}
				}
				err := edit(s, "changed", concurrent)
				failed := op == "stale" || op == "conflict" || op == "denied" || op == "pre-commit"
				if (err != nil) != failed {
					t.Fatalf("%s: %v", root, err)
				}
				result.WriteString(commitResult(err))
				if rev, err := s.LatestRevision(ctx); err != nil {
					t.Errorf("session after %s: %v", op, err)
				} else {
					fmt.Fprintf(&result, " HEAD:%d", rev)
				}
				if tokens != nil {
					l, err := s.GetLock(ctx, "f")
					if err != nil {
						t.Fatal(err)
					}
					fmt.Fprintf(&result, " locked:%v", l != nil)
				}
				return result.String()
			})
		})
	}
}

func TestApacheCommitCLI(t *testing.T) {
	compareCommits(t, commitDump(t), func(root, dir string) string {
		commitWrite(t, filepath.Join(dir, "repo/hooks/pre-revprop-change"), "#!/bin/sh\nexit 0\n")
		var result strings.Builder
		config := t.TempDir()
		run := func(tool string, args ...string) {
			args = append(args, "--non-interactive", "--config-dir", config, "--username", "alice", "--password", "secret")
			out := commitRun(t, dir, "", tool, args...)
			result.WriteString(strings.NewReplacer(root, "URL", dir, "DIR").Replace(out))
		}
		run("svn", "checkout", root, "wc")
		commitWrite(t, filepath.Join(dir, "wc/f"), "modified\n")
		run("svn", "commit", "wc", "-m", "modify")
		run("svn", "mkdir", root+"/new", "-m", "add")
		run("svn", "cp", root+"/f", root+"/new/copy", "-m", "copy")
		run("svn", "rm", root+"/d", "-m", "delete")
		commitWrite(t, filepath.Join(dir, "source"), "imported\n")
		run("svn", "import", "source", root+"/imported", "-m", "import")
		run("svnmucc", "-U", root, "-m", "multi", "mkdir", "more", "put", "source", "more/child", "propset", "test:p", "yes", "more")
		run("svn", "propset", "--revprop", "-r", "2", "test:rev", "ok", root)
		run("svn", "lock", "wc/f")
		commitWrite(t, filepath.Join(dir, "wc/f"), "locked\n")
		run("svn", "commit", "wc", "-m", "locked")
		return commitDate.ReplaceAllString(result.String(), "DATE")
	})
}

func commitTreeChanges(ctx context.Context, d delta.DirEditor, root string, includeDenied bool) error {
	if err := commitFile(ctx, d, "new", -1, "added"); err != nil {
		return err
	}
	if includeDenied {
		if err := commitFile(ctx, d, "denied", -1, "private"); err != nil {
			return err
		}
	}
	cp, err := d.AddFile(ctx, "copy", &delta.CopySource{Path: root + "/f", Rev: 1})
	if err != nil {
		return err
	}
	if err = cp.Close(ctx, nil); err != nil {
		return err
	}
	return d.DeleteEntry(ctx, "d", 1)
}

func TestApacheRevpropWrites(t *testing.T) {
	compareCommits(t, commitDump(t), func(root, dir string) string {
		s := commitSession(t, root)
		ctx := t.Context()
		var result []string
		change := func(value, old []byte, ignoreOld bool) {
			result = append(result, commitResult(s.ChangeRevProp(ctx, 1, "test:p", value, old, ignoreOld)))
		}
		change([]byte("disabled"), nil, true)
		commitWrite(t, filepath.Join(dir, "repo/hooks/pre-revprop-change"), "#!/bin/sh\nexit 0\n")
		change([]byte{}, nil, false)
		change([]byte("new"), []byte{}, false)
		change(nil, []byte("wrong"), false)
		change(nil, []byte("new"), false)
		change([]byte("last"), nil, true)
		return strings.Join(result, "\n")
	})
}
