package main

import (
	"net"
	"strings"
	"testing"

	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func TestConnectErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	none, err := svnpath.DirentToFileURL(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const connect = "E170013: Unable to connect to a repository at URL '"
	for _, tt := range []struct {
		name string
		args []string
		want []string
	}{
		{"svn refused", []string{"ls", "svn://" + closed + "/x"}, []string{connect + "svn://" + closed + "/x'", "Can't connect to host '127.0.0.1': "}},
		{"svn bad port", []string{"ls", "svn://127.0.0.1:99999/x"}, []string{connect, "invalid port"}},
		{"svn no host", []string{"ls", "svn://"}, []string{connect, "Unknown hostname ''"}},
		{"http refused", []string{"cat", "http://" + closed + "/x"}, []string{connect + "http://" + closed + "/x'", "Error running context: "}},
		{"no repository", []string{"co", none, "wc"}, []string{connect + none + "'", "E180001: Unable to open repository '" + none + "'"}},
		{"file host", []string{"ls", "file://otherhost/x"}, []string{connect, "E170000: Local URL 'file://otherhost/x' contains unsupported hostname"}},
		{"tunnel", []string{"ls", "svn+nope://h/x"}, []string{connect, "E125002: Undefined tunnel scheme 'nope'"}},
		{"scheme", []string{"ls", "foo://h/x"}, []string{"E170000: Unrecognized URL scheme for 'foo://h/x'"}},
		{"illegal", []string{"ls", "http://127.0.0.1:abc/x"}, []string{"E170000: Illegal repository URL 'http://127.0.0.1:abc/x'"}},
		{"parent", []string{"ls", none + "/a/../b"}, []string{"E125002: URL '" + none + "/a/../b' contains a '..' element"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if code := run(t.Context(), append([]string{"--non-interactive", "--config-dir", t.TempDir()}, tt.args...), strings.NewReader(""), &stdout, &stderr); code != 1 {
				t.Errorf("exit code %d", code)
			}
			lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
			if len(lines) != len(tt.want) {
				t.Fatal(stderr.String())
			}
			for i, want := range tt.want {
				if !strings.Contains(lines[i], want) {
					t.Errorf("line %q lacks %q", lines[i], want)
				}
			}
		})
	}
}
