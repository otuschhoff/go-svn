//go:build integration

package svnproto

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/rasvn"
)

// -i runs Apache's normal untunnelled server over stdin/stdout. Give both
// implementations identical scripts and the same FSFS repo; only challenges vary.
func TestApacheWire(t *testing.T) {
	exe, err := exec.LookPath("svnserve")
	if err != nil {
		t.Skip("svnserve not installed")
	}
	const auth = "( ANONYMOUS ( 0: ) ) "
	const latest = "( get-latest-rev ( ) ) "
	reparent := func(url string) string { return fmt.Sprintf("( reparent ( %d:%s ) ) ", len(url), url) }
	for _, tc := range []struct {
		name, config, input string
		count               int
		tunnel              string
	}{
		{"commands", "", hello + auth + latest + reparent("svn://h/repo/trunk") + reparent("svn://h/repo") + reparent("svn://h/other%20repo") + "( bogus ( ) ) " + latest, 15, ""},
		{"optional", "", "( 2 ( edit-pipeline svndiff1 mergeinfo ) 12:svn://h/repo 3:lib ( 3:app ) ) " + auth + latest, 6, ""},
		{"invalid-url", "", hello + auth + reparent("not-a-url"), 4, ""},
		{"malformed-dirent", "", hello + auth + "( get-dir ( 0: ( ) true true ( 1 ) ) ) ", 4, ""},
		{"malformed-file", "", hello + auth + "( get-file ( 0: ( ) true ) ) ", 4, ""},
		{"malformed", "", hello + auth + "( reparent ( 1 ) ) ", 4, ""},
		{"bad-command", "", hello + auth + "( 3 ( ) ) ", 4, ""},
		{"version", "", "( 1 ( edit-pipeline ) 12:svn://h/repo ) ", 1, ""},
		{"pipeline", "", "( 2 ( svndiff1 ) 12:svn://h/repo ) ", 1, ""},
		{"none", "anon-access = none\n", hello, 2, ""},
		{"no-anonymous", "anon-access = none\npassword-db = passwd\n", hello + auth, 3, ""},
		{"missing", "", "( 2 ( edit-pipeline ) 12:svn://h/gone ) ", 2, ""},
		{"bad-authz", "authz-db = missing\n", hello, 2, ""},
		{"denied-root", "authz-db = authz\n", hello + auth + latest + reparent("svn://h/repo/private"), 8, ""},
		{"retry", "password-db = passwd\nrealm = test\n", hello + "( OTHER ( ) ) " + auth, 5, ""},
		{"no-external", "", hello + "( EXTERNAL ( 0: ) ) " + auth, 5, ""},
		{"tunnel", private, hello + "( EXTERNAL ( 1:y ) ) ( EXTERNAL ( 1:x ) ) " + latest, 7, "x"},
		{"tunnel-empty", "", hello + "( EXTERNAL ( 0: ) ) " + latest, 6, "x"},
		{"malformed-cram", private, hello + "( CRAM-MD5 ( ) ) 34:a ABCDEF00000000000000000000000000 ", 4, ""},
		{"non-string-cram", "password-db = passwd\n", hello + "( CRAM-MD5 ( ) ) 1 " + auth, 5, ""},
		{"empty-passwd", private, hello + "( CRAM-MD5 ( ) ) 34:a 00000000000000000000000000000000 ", 4, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer(t)
			passwd := "[users]\na = b\n" //nolint:gosec // integration test fixture credentials
			if tc.name == "empty-passwd" {
				passwd = ""
			}
			configure(t, s, tc.config, passwd)
			args := make([]string, 0, 4)
			if tc.tunnel != "" {
				args = append(args, "-t", "--tunnel-user="+tc.tunnel)
			} else {
				args = append(args, "-i")
			}
			args = append(args, "-r", s.Locator.Root)
			cmd := exec.CommandContext(t.Context(), exe, args...) //nolint:gosec // integration test invokes local svnserve
			cmd.Stdin = strings.NewReader(tc.input)
			want, apacheErr := cmd.Output()
			var got bytes.Buffer
			goErr := s.ServeConn(t.Context(), struct {
				io.Reader
				io.Writer
			}{strings.NewReader(tc.input), &got}, tc.tunnel)
			a, b := rasvn.NewReader(bytes.NewReader(want)), rasvn.NewReader(bytes.NewReader(got.Bytes()))
			for i := 0; ; i++ {
				x, ex := a.Decode()
				y, ey := b.Decode()
				if errors.Is(ex, io.EOF) && errors.Is(ey, io.EOF) && i == tc.count {
					break
				}
				if len(x.List) == 2 && x.List[0].Word == "step" {
					normalizeChallenge(t, x)
					normalizeChallenge(t, y)
				}
				if ex != nil || ey != nil || !reflect.DeepEqual(x, y) {
					t.Fatalf("item %d (%v / %v)\nApache (%v): %s\nGo (%v): %s", i, ex, ey, apacheErr, want, goErr, got.String())
				}
			}
		})
	}
}

func normalizeChallenge(t *testing.T, item rasvn.Item) string {
	t.Helper()
	var status, challenge string
	if err := rasvn.ParseTuple(item.List, "w(c)", &status, &challenge); err != nil || status != "step" ||
		!regexp.MustCompile(`^<[0-9]+\.[0-9]+@[^>]+>$`).MatchString(challenge) {
		t.Fatalf("invalid CRAM step: %v", err)
	}
	item.List[1].List[0] = rasvn.String(nil)
	return challenge
}

func TestApacheCRAM(t *testing.T) {
	exe, err := exec.LookPath("svnserve")
	if err != nil {
		t.Skip("svnserve not installed")
	}
	for _, config := range []string{"anon-access = read\nauth-access = write\npassword-db = passwd\n", private} {
		t.Run(strings.Split(config, "\n")[0], func(t *testing.T) {
			s := newServer(t)
			configure(t, s, config, "[users]\na = b\n")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-i", "-r", s.Locator.Root) //nolint:gosec // integration test invokes local svnserve
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Wait() }()
			defer func() { _ = in.Close() }()
			client, peer := net.Pipe()
			defer func() { _ = client.Close() }()
			go func() { _ = s.ServeConn(ctx, peer, "") }()

			run := func(r io.Reader, w io.Writer) []rasvn.Item {
				reader := rasvn.NewReader(r)
				var items []rasvn.Item
				read := func() rasvn.Item {
					item, err := reader.Decode()
					if err != nil {
						t.Fatalf("item %d: %v", len(items), err)
					}
					items = append(items, item)
					return item
				}
				send := func(data string) {
					if _, err := io.WriteString(w, data); err != nil {
						t.Fatal(err)
					}
				}
				read()
				send(hello)
				read()
				for _, attempt := range []struct{ user, password string }{
					{"unknown", "b"}, {"a", "wrong"}, {"a", "b"},
				} {
					send("( CRAM-MD5 ( ) ) ")
					challenge := normalizeChallenge(t, read())
					mac := hmac.New(md5.New, []byte(attempt.password))
					mac.Write([]byte(challenge))
					response := fmt.Sprintf("%s %x", attempt.user, mac.Sum(nil))
					send(fmt.Sprintf("%d:%s ", len(response), response))
					read()
				}
				read()
				send("( get-latest-rev ( ) ) ")
				read()
				read()
				return items
			}
			want := run(out, in)
			got := run(client, client)
			for i := range want {
				if !reflect.DeepEqual(want[i], got[i]) {
					t.Fatalf("item %d: Apache %v, Go %v", i, want[i], got[i])
				}
			}
		})
	}
}
