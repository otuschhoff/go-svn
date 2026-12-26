//go:build integration

package svnproto

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func readFixture(t *testing.T) *Server {
	t.Helper()
	t.Setenv("LC_ALL", "C")
	s := newServer(t)
	root := s.Locator.Root
	for name, data := range map[string][]byte{"small": []byte("hello\n"), "large": bytes.Repeat([]byte("a\x00b"), 400001)} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	u, err := svnpath.DirentToFileURL(filepath.Join(root, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "svnmucc", "-U", u, "--username", "alice", "-m", "seed", //nolint:gosec // integration test invokes local svnmucc
		"mkdir", "d", "propset", "inherited", "parent", "d", "mkdir", "d/sub", "propset", "private", "value", "d/sub",
		"put", "small", "d/f", "propset", "p", "value", "d/f", "put", "large", "big")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return s
}

func TestApacheReads(t *testing.T) {
	s := readFixture(t)
	a, b := readServers(t, s)
	t.Run("rasvn", func(t *testing.T) {
		read := func(root string) []any {
			ctx := t.Context()
			session, _, err := ra.Open(ctx, root+"/d", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = session.Close() }()
			var result []any
			record := func(values ...any) {
				if err := values[len(values)-1]; err != nil {
					t.Fatal(err)
				}
				result = append(result, values...)
			}
			record(session.DatedRevision(ctx, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)))
			record(session.RevProps(ctx, 1))
			record(session.RevProp(ctx, 1, "svn:log"))
			record(session.RevProp(ctx, 1, "missing"))
			for _, name := range []string{"", "f", "missing"} {
				record(session.CheckPath(ctx, name, svn.InvalidRevnum))
				record(session.Stat(ctx, name, 1))
			}
			var buf bytes.Buffer
			record(session.GetFile(ctx, "f", svn.InvalidRevnum, &buf, true))
			result = append(result, buf.String())
			for _, fields := range []svn.DirentFields{0, svn.DirentAll, svn.DirentTime} {
				entries, rev, props, err := session.GetDir(ctx, "", 1, fields)
				slices.SortFunc(entries, func(a, b svn.Dirent) int { return strings.Compare(a.Path, b.Path) })
				record(entries, rev, props, err)
			}
			return result
		}
		want, got := read(a), read(b)
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("Apache: %v\nGo: %v", want, got)
		}
	})
	for _, tc := range []struct{ args, path string }{
		{"info", ""}, {"cat", "/d/f"}, {"ls -v", "/d"}, {"proplist -v", "/d/f"}, {"propget --revprop -r 1 svn:log", ""}, {"info -r {2100-01-01}", ""},
	} {
		t.Run(tc.args, func(t *testing.T) {
			compareCLI(t, a, b, tc.args+" ROOT"+tc.path)
		})
	}
}

func readServers(t *testing.T, s *Server) (string, string) {
	apache := servers.StartSvnserve(t, s.Locator.Root, servers.SvnserveOptions{})
	t.Cleanup(func() { apache.Close() })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return apache.URL + "repo", "svn://" + l.Addr().String() + "/repo"
}

func compareCLI(t *testing.T, a, b, command string) {
	t.Helper()
	run := func(root string) (string, int, string) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		args := append(strings.Fields(strings.ReplaceAll(command, "ROOT", root)), "--non-interactive", "--config-dir", t.TempDir())
		cmd := exec.CommandContext(ctx, "svn", args...) //nolint:gosec // integration test invokes local svn
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(out), root, "URL"), cmd.ProcessState.ExitCode(), stderr.String()
	}
	want, status, stderr := run(a)
	got, code, msg := run(b)
	if status != 0 {
		t.Fatalf("Apache: %d %s", status, stderr)
	}
	if code != status || got != want {
		t.Fatalf("Apache: %d %s\nGo: %d %s %s", status, want, code, got, msg)
	}
}

func TestApacheReadWire(t *testing.T) {
	s := readFixture(t)
	for _, command := range []string{
		"get-dated-rev ( 27:2100-01-01T00:00:00.000000Z )",
		"get-dated-rev ( 3:bad )",
		"rev-proplist ( 1 )",
		"rev-proplist ( 99 )",
		"rev-prop ( 1 7:svn:log )",
		"rev-prop ( 1 1:x )",
		"rev-prop ( 99 1:x )",
		"stat ( 0: ( 0 ) )",
		"stat ( 5:d/f/x ( ) )",
		"check-path ( 5:d/f/x ( ) )",
		"get-dir ( 5:d/f/x ( ) true true )",
		"get-file ( 5:d/f/x ( ) true true )",
		"get-dir ( 1:x ( ) false false ( ) true )",
		"get-dir ( 3:d/x ( ) false false ( ) true )",
		"get-dir ( 7:d/sub/x ( ) false false ( ) true )",
		"get-dir ( 3:x/y ( ) false false ( ) true )",
		"get-dir ( 3:x/y ( ) false true ( ) true )",
		"get-dir ( 5:d/f/x ( ) false false ( ) true )",
		"get-dir ( 5:d/f/x ( ) true false ( ) true )",
		"get-dir ( 5:d/f/x ( ) true false )",
		"get-dir ( 5:d/f/x ( ) false true ( ) true )",
		"get-dir ( 3:d/f ( ) true false ( ) true )",
		"get-dir ( 3:x/y ( ) true false ( ) true )",
		"stat ( 0: ( ) )",
		"stat ( 3:d/f ( ) )",
		"stat ( 1:x ( ) )",
		"stat ( 1:d ( 99 ) )",
		"check-path ( 1:d ( ) )",
		"check-path ( 1:x ( ) )",
		"check-path ( 1:d ( 99 ) )",
		"get-file ( 3:d/f ( ) true true true )",
		"get-file ( 3:d/f ( 1 ) false false true )",
		"get-file ( 3:big ( ) false true )",
		"get-file ( 1:d ( ) false false )",
		"get-file ( 1:x ( ) true true )",
		"get-file ( 3:d/f ( 99 ) true true )",
		"get-dir ( 1:d ( ) true true )",
		"get-dir ( 1:d ( ) false true ( ) )",
		"get-dir ( 1:d ( ) false true ( size has-props other ) )",
		"get-dir ( 1:d ( ) false true ( time ) )",
		"get-dir ( 5:d/sub ( ) true true ( kind ) true )",
		"get-dir ( 3:d/f ( ) true false )",
		"get-dir ( 3:d/f ( ) false true )",
		"get-dir ( 1:x ( ) false false )",
		"get-dir ( 1:x ( ) true true )",
		"get-dir ( 1:d ( 99 ) false false )",
		"get-file ( 3:d/f ( 1 ) true false )",
		"get-dir ( 1:d ( ) false true ( created-rev ) )",
		"get-dir ( 1:d ( ) false true ( last-author ) )",
		"get-dir ( 1:d ( ) false true ( kind ) )",
		"get-dir ( 1:x ( ) false true )",
		"get-file ( 3:x/y ( ) false true )",
	} {
		t.Run(command, func(t *testing.T) { compareReadWire(t, s, command, "") })
	}
	configure(t, s, "authz-db = authz\n", "")
	if err := os.WriteFile(filepath.Join(s.Locator.Root, "repo/conf/authz"), []byte("[repo:/]\n* = r\n[repo:/d/f]\n* =\n[repo:/d/sub]\n* =\n[repo:/d/sub/x]\n* = r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"", "alice"} {
		for _, command := range []string{
			"check-path ( 3:d/f ( ) )",
			"stat ( 3:d/f ( ) )",
			"get-file ( 3:d/f ( ) true true )",
			"get-dir ( 3:d/f ( ) true true )",
			"get-dir ( 1:d ( ) false true )",
			"get-dir ( 7:d/sub/x ( ) false false ( ) true )",
			"rev-proplist ( 1 )",
			"rev-prop ( 1 7:svn:log )",
		} {
			t.Run("authz/"+user+"/"+command, func(t *testing.T) { compareReadWire(t, s, command, user) })
		}
	}
}

func compareReadWire(t *testing.T, s *Server, command, user string) {
	t.Helper()
	args := make([]string, 0, 4)
	auth := "( ANONYMOUS ( 0: ) ) "
	if user != "" {
		args = append(args, "-t", "--tunnel-user="+user)
		auth = "( EXTERNAL ( 0: ) ) "
	} else {
		args = append(args, "-i")
	}
	args = append(args, "-r", s.Locator.Root)
	input := hello + auth + "( " + command + " ) ( get-latest-rev ( ) ) "
	cmd := exec.CommandContext(t.Context(), "svnserve", args...) //nolint:gosec // integration test invokes local svnserve
	cmd.Stdin = strings.NewReader(input)
	want, err := cmd.Output()
	if err != nil {
		t.Fatalf("Apache: %v: %.500s", err, want)
	}
	var got bytes.Buffer
	if err := s.ServeConn(t.Context(), struct {
		io.Reader
		io.Writer
	}{strings.NewReader(input), &got}, user); err != nil {
		t.Fatal(err)
	}
	a, b := rasvn.NewReader(bytes.NewReader(want)), rasvn.NewReader(&got)
	for i := 0; ; i++ {
		x, ex := a.Decode()
		y, ey := b.Decode()
		if errors.Is(ex, io.EOF) && errors.Is(ey, io.EOF) && i >= 7 {
			break
		}
		if i == 5 && x.Kind == rasvn.ListKind && y.Kind == rasvn.ListKind {
			orderReadMaps(command, x)
			orderReadMaps(command, y)
		}
		if ex != nil || ey != nil || !reflect.DeepEqual(x, y) {
			t.Fatalf("item %d: Apache (%v): %.1000s\nGo (%v): %.1000s", i, ex, wireItem(x), ey, wireItem(y))
		}
	}
}

func wireItem(item rasvn.Item) string {
	var b bytes.Buffer
	w := rasvn.NewWriter(&b)
	_ = w.Encode(item)
	_ = w.Flush()
	return b.String()
}

// APR hashes have no wire ordering. Compare every key/value and dirent, but
// preserve tuple, ancestor and chunk order.
func orderReadMaps(command string, item rasvn.Item) {
	if len(item.List) != 2 || item.List[0].Word != "success" {
		return
	}
	tuple := item.List[1].List
	sortMap := func(i int) {
		if i >= len(tuple) {
			return
		}
		slices.SortFunc(tuple[i].List, func(a, b rasvn.Item) int { return bytes.Compare(a.List[0].String, b.List[0].String) })
	}
	switch strings.Fields(command)[0] {
	case "get-iprops":
		for _, parent := range tuple[0].List {
			tuple = parent.List
			sortMap(1)
		}
	case "rev-proplist", "get-mergeinfo", "get-locks":
		sortMap(0)
	case "get-file":
		sortMap(2)
	case "get-dir":
		sortMap(1)
		sortMap(2)
	}
}
