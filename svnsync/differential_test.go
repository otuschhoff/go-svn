//go:build integration

package svnsync

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/radav"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func command(t *testing.T, input []byte, tool string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), tool, args...) //nolint:gosec // integration test invokes local tool
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", tool, args, err, stderr.String())
	}
	return data
}

func fileURL(t *testing.T, dir string) string {
	t.Helper()
	u, err := svnpath.DirentToFileURL(dir)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func session(t *testing.T, url string, cb *ra.Callbacks) ra.Session {
	t.Helper()
	s, _, err := ra.Open(t.Context(), url, cb)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDifferential(t *testing.T) {
	var cmdline string
	var dumps []string
	if ref := os.Getenv("SVN_SRC"); ref != "" {
		cmdline = filepath.Join(ref, "subversion", "tests", "cmdline")
		upstreamDir := filepath.Join(cmdline, "svnsync_tests_data")
		files, err := filepath.Glob(filepath.Join(upstreamDir, "*.dump"))
		if err != nil {
			t.Fatalf("glob upstream dumps in %s: %v", upstreamDir, err)
		}
		dumps = append(dumps, files...)
	}
	repoDumps, err := filepath.Glob(filepath.Join("..", "testdata", "repos", "*.dump"))
	if err != nil || len(repoDumps) == 0 {
		t.Fatalf("missing local testdata dumps: %v", err)
	}
	dumps = append(dumps, repoDumps...)
	for _, lane := range []string{"file", "svnserve", "gosvnserve", "https", "https-authz"} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if err := os.Chmod(root, 0o755); err != nil {
				t.Fatal(err)
			}
			base := fileURL(t, root) + "/"
			cb := &ra.Callbacks{Config: config.New()}
			args := []string{"--non-interactive", "--no-auth-cache", "--config-dir", t.TempDir()}
			switch lane {
			case "svnserve", "gosvnserve":
				var opts servers.SvnserveOptions
				if lane == "gosvnserve" {
					opts.Path = filepath.Join(t.TempDir(), lane)
					command(t, nil, "go", "build", "-o", opts.Path, "../cmd/gosvnserve")
				}
				server := servers.StartSvnserve(t, root, opts)
				defer server.Close()
				base = server.URL
			case "https", "https-authz":
				opts := servers.DockerOptions{TLS: true}
				if lane == "https-authz" {
					opts.AuthzFile = filepath.Join(t.TempDir(), "authz")
					if err := os.WriteFile(opts.AuthzFile, []byte("[/]\nfixture = r\n[/tags]\nfixture =\n[/branches/feature/moved.txt]\nfixture =\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				server := servers.StartDockerServers(t, root, opts)
				base = server.HTTPURL
				cb.Auth.Prompt.Simple = func(context.Context, string, string, bool) (*auth.Credentials, error) {
					return &auth.Credentials{Username: server.Username, Password: server.Password}, nil
				}
				cb.Auth.Prompt.SSLServerTrust = func(_ context.Context, _ string, f uint32, _ string, _ bool) (*auth.Credentials, error) {
					return &auth.Credentials{Failures: f}, nil
				}
				args = append(args, "--source-username", server.Username, "--source-password", server.Password, "--source-trust-server-cert-failures=unknown-ca,cn-mismatch")
			}
			for _, dump := range dumps {
				name := filepath.Base(dump)
				t.Run(name, func(t *testing.T) {
					data, err := os.ReadFile(dump) //nolint:gosec // test fixture dump path
					if err != nil {
						t.Fatal(err)
					}
					dir := filepath.Join(root, name)
					command(t, nil, "svnadmin", "create", dir)
					command(t, data, "svnadmin", "load", "-q", "--bypass-prop-validation", dir)
					uuid := strings.TrimSpace(string(command(t, nil, "svnlook", "uuid", dir)))
					src := base + name
					var encoding string
					options := args
					switch name {
					case "copy-bad-encoding.dump":
						encoding = "ISO-8859-3"
						options = append(options, "--source-prop-encoding", encoding)
					case "svnsync-trunk-only.dump":
						src += "/trunk"
					case "svnsync-trunk-A-changes.dump":
						src += "/trunk/A"
					case "descend-into-replace.dump":
						src += "/trunk/H"
					}
					create := func(client string) string {
						dst := filepath.Join(t.TempDir(), client)
						command(t, nil, "svnadmin", "create", dst)
						command(t, nil, "svnadmin", "setuuid", dst, uuid)
						if client == "apache" || lane != "file" {
							testutil.InstallAcceptingHook(t, dst, "pre-revprop-change")
						}
						return dst
					}
					oracle, dst := create("apache"), create("go")
					apache := func(cmd string) {
						command(t, nil, "svnsync", append([]string{cmd, fileURL(t, oracle), src}, options...)...)
					}
					// svnsync_tests.py: setup_and_sync and verify_mirror. Both mirrors use
					// the same source URL and UUID, so even the three sync properties must match.
					compare := func() {
						want := command(t, nil, "svnadmin", "dump", "-q", oracle)
						got := command(t, nil, "svnadmin", "dump", "-q", dst)
						if !bytes.Equal(want, got) {
							if cmdline == "" {
								t.Fatalf("mirror dump differs from svnsync oracle (set SVN_SRC for parsed diff)")
							}
							compareParsed(t, cmdline, want, got)
						}
					}
					apache("init")
					apache("sync")
					m := Mirror{Source: session(t, src, cb), SourcePropEncoding: encoding}
					if lane == "file" {
						repo, err := repos.Open(t.Context(), dst)
						check(t, err)
						m.Destination = privateDestination(t, repo)
					} else {
						m.Destination = session(t, fileURL(t, dst), nil)
					}
					check(t, m.Init(t.Context(), false))
					if name == "copies.dump" { // Interrupt after committing r1, before its revprops/checkpoint.
						ctx, cancel := context.WithCancel(t.Context())
						m.Notify = func(s string) {
							if s == "Committed revision 1.\n" {
								cancel()
							}
						}
						err := m.Sync(ctx)
						cancel()
						if !errors.Is(err, context.Canceled) || prop(t, m.Destination, 0, copying) != "1" || prop(t, m.Destination, 0, last) != "0" {
							t.Fatal("interruption not observed", err)
						}
						m.Notify = nil
						m.Source = session(t, src, cb)
					}
					check(t, m.Sync(t.Context()))
					compare()
					apache("copy-revprops")
					check(t, m.CopyRevProps(t.Context(), 0, svn.InvalidRevnum))
					compare()
				})
			}
		})
	}
}

// svntest/verify.py: compare_dump_files compares parsed properties/nodes,
// not hash iteration order. Use the very same parser without any ignore flags.
func compareParsed(t *testing.T, cmdline string, want, got []byte) {
	t.Helper()
	dir := t.TempDir()
	for i, v := range [][]byte{want, got} {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), v, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	command(t, nil, "python3", "-B", "-c", `import sys, difflib, pprint
sys.path.insert(0, sys.argv[1])
from svntest.verify import DumpParser
def parse(n):
    with open(sys.argv[2]+'/'+n, 'rb') as f: return DumpParser(f.readlines()).parse()
a, b = parse('0'), parse('1')
if a != b:
    sys.exit('\n'.join(difflib.unified_diff(pprint.pformat(a).splitlines(), pprint.pformat(b).splitlines())))`, cmdline, dir)
}
