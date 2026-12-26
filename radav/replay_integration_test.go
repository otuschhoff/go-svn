//go:build integration

package radav_test

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/svn"
)

// Replay supplies -1; the destination's commit editor needs its actual base.
type mirrorEditor struct {
	delta.Editor
	base svn.Revnum
}

func (e mirrorEditor) OpenRoot(ctx context.Context, _ svn.Revnum) (delta.DirEditor, error) {
	return e.Editor.OpenRoot(ctx, e.base)
}

// Compare the repositories produced by ra_serf and radav, not svndiff encodings.
// The full transcript matrix shares TestReportsSvnserve's oracle in ra/ralocal.
func TestReplayDumpHTTPD(t *testing.T) {
	servers.RunReplayDAV(t, compareReplayDump)
}

func compareReplayDump(t *testing.T, root string, server *servers.HTTPD, rules string) {
	admin, reason := testutil.FindTool("svnadmin", "GOSVN_SVNADMIN")
	if reason != "" {
		t.Fatal(reason)
	}
	rdump, reason := testutil.FindTool("svnrdump", "GOSVN_SVNRDUMP")
	if reason != "" {
		t.Fatal(reason)
	}
	run := func(input []byte, tool string, args ...string) []byte {
		t.Helper()
		cmd := exec.Command(tool, args...) //nolint:gosec // integration test invokes local svn
		cmd.Stdin = bytes.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		data, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %s: %v: %s", tool, args[0], err, &stderr)
		}
		return data
	}
	source := filepath.Join(root, "repo")
	oracle := filepath.Join(t.TempDir(), "oracle")
	mirror := filepath.Join(t.TempDir(), "mirror")
	for _, dir := range []string{source, oracle, mirror} {
		run(nil, admin, "create", dir)
	}
	data, err := os.ReadFile("../testdata/repos/basic.dump")
	if err != nil {
		t.Fatal(err)
	}
	run(data, admin, "load", "-q", source)
	endpoint, user, password := server.URL, server.Username, server.Password
	cb := &ra.Callbacks{Config: config.New()}
	cb.Auth.Prompt.Simple = func(context.Context, string, string, bool) (*auth.Credentials, error) {
		return &auth.Credentials{Username: user, Password: password}, nil
	}
	cb.Auth.Prompt.SSLServerTrust = func(_ context.Context, _ string, failures uint32, _ string, _ bool) (*auth.Credentials, error) {
		return &auth.Credentials{Failures: failures}, nil
	}
	ctx := t.Context()
	remote, _, err := ra.Open(ctx, endpoint+"repo", cb)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	args := []string{"--non-interactive", "--no-auth-cache", "--config-dir", t.TempDir(), "--trust-server-cert-failures=unknown-ca,cn-mismatch", "--username", user, "--password", password, remote.URL()}
	dump := run(nil, rdump, append([]string{"dump", "-q", "--incremental", "-r1:HEAD"}, args...)...)
	if bytes.Contains(dump, []byte("Node-path: tags\n")) != (rules == "") {
		t.Fatal("unexpected visibility of tags in svnrdump")
	}
	run(dump, admin, "load", "-q", "--force-uuid", oracle)
	uuid, err := remote.UUID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	run(nil, admin, "setuuid", mirror, uuid)
	testutil.InstallAcceptingHook(t, mirror, "pre-revprop-change")
	local, _, err := ra.Open(ctx, (&url.URL{Scheme: "file", Path: mirror}).String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = local.Close() }()
	err = remote.ReplayRange(ctx, 1, 4, 0, true, func(r svn.Revnum, p svn.Props) (delta.Editor, error) {
		e, commitErr := local.GetCommitEditor(ctx, p, nil, false, nil)
		if commitErr != nil {
			return nil, commitErr
		}
		return mirrorEditor{e, r - 1}, nil
	}, func(r svn.Revnum, p svn.Props, e delta.Editor) error {
		if closeErr := e.CloseEdit(ctx); closeErr != nil {
			return closeErr
		}
		return local.ChangeRevProp(ctx, r, "svn:date", p["svn:date"], nil, true)
	})
	if err != nil {
		t.Fatal(err)
	}
	canonical := func(dir string) []byte { return run(nil, admin, "dump", "-q", "--incremental", "-r1:4", dir) }
	if want, got := canonical(oracle), canonical(mirror); !bytes.Equal(want, got) {
		t.Fatalf("svnrdump mirror:\n%s\nradav mirror:\n%s", want, got)
	}
	if rules == "" {
		return
	}
	// libsvn_repos/fs-wrap.c: svn_repos_fs_revision_proplist. Only tags
	// is hidden in r1; every change is hidden in the new r5.
	client := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	run(nil, client, "mkdir", (&url.URL{Scheme: "file", Path: source + "/tags/private"}).String(), "-m", "hidden")
	for r, count := range map[svn.Revnum]int{1: 2, 5: 0} {
		data := run(nil, client, append([]string{"proplist", "--revprop", "--xml", "-v", fmt.Sprintf("-r%d", r)}, args...)...)
		var list struct {
			Props []struct {
				Name  string `xml:"name,attr"`
				Value string `xml:",chardata"`
			} `xml:"revprops>property"`
		}
		if err := xml.Unmarshal(data, &list); err != nil || len(list.Props) != count {
			t.Fatalf("ra_serf r%d: %s (%v)", r, data, err)
		}
		want := svn.Props{}
		for _, p := range list.Props {
			want[p.Name] = []byte(p.Value)
		}
		got, err := remote.RevProps(ctx, r)
		if err != nil || !maps.EqualFunc(got, want, bytes.Equal) {
			t.Fatalf("r%d: radav %q (%v), ra_serf %q", r, got, err, want)
		}
	}
}
