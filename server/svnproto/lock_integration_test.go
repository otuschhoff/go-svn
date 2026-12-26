//go:build integration

package svnproto

import (
	"crypto/hmac"
	"crypto/md5"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/rasvn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

var lockUUID = regexp.MustCompile(`opaquelocktoken:[0-9a-f-]+`)

func compareLocks(t *testing.T, anon bool, run func(root, dir string) string) {
	dump := commitDump(t)
	var want string
	for i := range 2 {
		s := newServer(t)
		dir := s.Locator.Root
		commitRun(t, dir, dump, "svnadmin", "load", "-q", "--force-uuid", "repo")
		config := private + "authz-db = authz\n"
		if anon {
			config = "anon-access = write\nauth-access = none\n"
			fileURL, err := svnpath.DirentToFileURL(filepath.Join(dir, "repo/f"))
			if err != nil {
				t.Fatal(err)
			}
			commitRun(t, dir, "", "svn", "lock", "--username", "alice", fileURL)
		}
		configure(t, s, config, "[users]\nalice = secret\nbob = secret\n")
		commitWrite(t, filepath.Join(dir, "repo/conf/authz"), "[repo:/]\n* = rw\n[repo:/denied]\n* = r\n")
		a, b := readServers(t, s)
		got := run([]string{a, b}[i], dir)
		got = commitDate.ReplaceAllString(lockUUID.ReplaceAllString(got, "TOKEN"), "DATE")
		if i == 0 {
			want = got
		} else if got != want {
			t.Errorf("Apache:\n%s\nGo:\n%s", want, got)
		}
	}
}

func TestApacheLockWire(t *testing.T) {
	for _, anon := range []bool{false, true} {
		compareLocks(t, anon, func(root, _ string) string {
			var log strings.Builder
			connect := func(user string) func(string, int) rasvn.Item {
				conn, err := net.DialTimeout("tcp", strings.TrimSuffix(strings.TrimPrefix(root, "svn://"), "/repo"), 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
				r := rasvn.NewReader(conn)
				read := func() rasvn.Item {
					item, readErr := r.Decode()
					if readErr != nil {
						t.Fatalf("%v after %s", readErr, log.String())
					}
					return item
				}
				send := func(cmd string) {
					if _, err := io.WriteString(conn, cmd); err != nil {
						t.Fatal(err)
					}
				}
				read()
				send(hello)
				read()
				if anon {
					send("( ANONYMOUS ( 0: ) ) ")
				} else {
					send("( CRAM-MD5 ( ) ) ")
					challenge := normalizeChallenge(t, read())
					mac := hmac.New(md5.New, []byte("secret"))
					mac.Write([]byte(challenge))
					response := fmt.Sprintf("%s %x", user, mac.Sum(nil))
					send(fmt.Sprintf("%d:%s ", len(response), response))
				}
				read()
				read()
				return func(cmd string, n int) rasvn.Item {
					send("( " + cmd + " ) ")
					status := read()
					fmt.Fprintln(&log, wireItem(status))
					if status.List[0].Word == "failure" {
						return status
					}
					for range n {
						fmt.Fprintln(&log, wireItem(read()))
					}
					result := read()
					fmt.Fprintln(&log, wireItem(result))
					return result
				}
			}
			alice := connect("alice")
			if anon {
				alice("unlock ( 1:f ( ) false )", 0)
				alice("unlock-many ( true ( ( 1:f ( ) ) ) )", 2)
				alice("unlock ( 1:f ( ) true )", 0)
				return log.String()
			}
			bob := connect("bob")
			alice("lock ( 1:f ( ) false ( 0 ) )", 0)
			alice("lock ( 7:missing ( ) false ( ) )", 0)
			alice("lock ( 1:d ( ) false ( ) )", 0)
			alice("lock ( 7:missing ( ) false ( 1 ) )", 0)
			l := alice("lock ( 1:f ( 4:note ) false ( 1 ) )", 0)
			token := wireItem(l.List[1].List[0].List[1])
			bob("lock ( 1:f ( ) false ( ) )", 0)
			alice("unlock ( 1:f ( 3:bad ) false )", 0)
			alice("unlock ( 1:f ( ) false )", 0)
			bob("unlock ( 1:f ( "+token+") false )", 0)
			alice("unlock ( 1:f ( "+token+") false )", 0)
			alice("lock-many ( ( ) false ( ( 1:f ( 0 ) ) ( 7:missing ( ) ) ( 6:denied ( ) ) ) )", 4)
			alice("lock-many ( ( 4:note ) false ( ( 1:f ( ) ) ( 6:denied ( ) ) ( 3:./f ( ) ) ) )", 4)
			bob("lock ( 1:f ( ) true ( ) )", 0)
			alice("lock-many ( ( ) true ( ( 1:f ( 1 ) ) ) )", 2)
			bob("unlock ( 1:f ( ) true )", 0)
			bob("lock-many ( ( ) false ( ( 1:f ( ) ) ) )", 2)
			alice("unlock-many ( true ( ( 3:./f ( ) ) ( 6:denied ( ) ) ( 7:missing ( ) ) ) )", 4)
			return log.String()
		})
	}
}

func TestApacheLockCLI(t *testing.T) {
	compareLocks(t, false, func(root, dir string) string {
		var out strings.Builder
		run := func(user string, args ...string) {
			args = append(args, "--non-interactive", "--config-dir", dir, "--no-auth-cache", "--username", user, "--password", "secret")
			out.WriteString(commitRun(t, dir, "", "svn", args...))
		}
		run("alice", "co", "-q", root, "wc")
		run("alice", "lock", "wc/f", "-m", "reserved")
		run("alice", "info", "wc/f")
		run("alice", "unlock", "wc/f")
		run("alice", "lock", root+"/f", "-m", "remote")
		run("bob", "status", "-u", "wc")
		run("bob", "unlock", "--force", root+"/f")
		text := strings.NewReplacer(root, "URL", dir, "DIR").Replace(out.String())
		return regexp.MustCompile(`(?m)^(Lock Created|Text Last Updated): .*`).ReplaceAllString(text, "$1: DATE")
	})
}
