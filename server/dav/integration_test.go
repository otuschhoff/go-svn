//go:build integration

package dav

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/radav/davxml"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Namespace prefixes, XML syntax and indentation are not data. Apache iterates
// APR hashes for properties, log fields and directory entries in varying order.
// Preserve repeated report records and editor ordering, and all leaf text.
type tree struct {
	XMLName  xml.Name
	Attrs    []xml.Attr `xml:",any,attr"`
	Text     string     `xml:",chardata"`
	Children []tree     `xml:",any"`
}

func (x tree) canonical() string {
	var attrs []string
	children := make([]string, 0, len(x.Children))
	for _, a := range x.Attrs {
		if a.Name.Space != "xmlns" && a.Name.Local != "xmlns" {
			attrs = append(attrs, fmt.Sprintf("%v=%q", a.Name, a.Value))
		}
	}
	slices.Sort(attrs)
	for _, c := range x.Children {
		children = append(children, c.canonical())
	}
	if len(children) > 0 && strings.TrimSpace(x.Text) == "" {
		x.Text = ""
	}
	// Inherited property names and values are paired, although their map order varies.
	if x.XMLName.Local == "iprop-item" && len(children) > 0 {
		for i := 1; i+1 < len(children); i += 2 {
			children[i] += children[i+1]
			children[i+1] = ""
		}
		slices.Sort(children[1:])
	}
	switch x.XMLName.Local {
	case "prop", "multistatus", "log-item", "file-rev", "get-locations-report":
		slices.Sort(children)
	}
	return fmt.Sprintf("%v%v%q{%s}", x.XMLName, attrs, x.Text, strings.Join(children, "\n"))
}

func loadDumps(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if e := os.Chmod(root, 0o755); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"basic", "mergeinfo", "unicode", "props", "binary"} {
		repo := filepath.Join(root, name)
		if out, e := exec.Command("svnadmin", "create", repo).CombinedOutput(); e != nil { //nolint:gosec // integration test invokes local svnadmin
			t.Fatal(e, string(out))
		}
		data, e := os.ReadFile("../../testdata/repos/" + name + ".dump") //nolint:gosec // fixture name from fixed test list
		if e != nil {
			t.Fatal(e)
		}
		c := exec.Command("svnadmin", "load", "-q", repo) //nolint:gosec // integration test invokes local svnadmin
		c.Stdin = bytes.NewReader(data)
		if out, e := c.CombinedOutput(); e != nil {
			t.Fatal(e, string(out))
		}
	}
	readmeURL, err := svnpath.DirentToFileURL(filepath.Join(root, "basic/trunk/README.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("svn", "lock", "--username", "fixture", "-m", "read fixture", readmeURL).CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svn
		t.Fatal(err, string(out))
	}
	return root
}

type (
	probe  struct{ method, path, body, depth string }
	result struct {
		status  int
		headers http.Header
		body    string
	}
)

func (p probe) run(t *testing.T, base string, anonymous bool, label string) result {
	t.Helper()
	r, e := http.NewRequest(p.method, base+p.path, strings.NewReader(p.body))
	if e != nil {
		t.Fatal(e)
	}
	if !anonymous {
		r.SetBasicAuth("fixture", "fixture")
	}
	r.Header.Set("Accept-Encoding", "identity")
	if p.depth != "" {
		r.Header.Set("Depth", p.depth)
	}
	if p.body != "" {
		r.Header.Set("Content-Type", "text/xml")
	}
	if label != "" {
		r.Header.Set("Label", label)
	}
	if p.method == "GET" && strings.Contains(p.path, "/ver/") {
		r.Header.Set("X-SVN-VR-Base", "/svn/basic/!svn/ver/2/trunk/README.txt")
	}
	resp, e := http.DefaultClient.Do(r)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	body, e := io.ReadAll(resp.Body)
	if e != nil {
		t.Fatal(e)
	}
	h := resp.Header
	for _, k := range []string{"Date", "Server", "Keep-Alive"} {
		h.Del(k)
	}
	// httpd appends a deployment-specific ServerSignature (version, host and port).
	if strings.HasPrefix(h.Get("Content-Type"), "text/html") && resp.StatusCode == 404 {
		if start := bytes.Index(body, []byte("<address>")); start >= 0 {
			if end := bytes.Index(body[start:], []byte("</address>\n")); end >= 0 {
				body = append(body[:start], body[start+end+len("</address>\n"):]...)
			}
		}
		h.Del("Content-Length")
	}
	if strings.HasPrefix(h.Get("Content-Type"), "text/xml") {
		// Byte length varies with namespace prefixes and whitespace; check the
		// length on the wire before comparing canonical forms.
		if resp.ContentLength >= 0 && int64(len(body)) != resp.ContentLength {
			t.Fatal("bad Content-Length")
		}
		h.Del("Content-Length")
		var doc tree
		if e = davxml.PropertyDecoder(body).Decode(&doc); e != nil {
			t.Fatal(e, string(body))
		}
		body = []byte(doc.canonical())
	}
	return result{resp.StatusCode, h, string(body)}
}

func TestApacheDAV(t *testing.T) {
	root := loadDumps(t)
	for _, v1 := range []bool{false, true} {
		for _, restricted := range []bool{false, true} {
			for _, anonymous := range []bool{false, true} {
				t.Run(fmt.Sprintf("v1=%t/authz=%t/anonymous=%t", v1, restricted, anonymous), func(t *testing.T) {
					t.Parallel()
					rules := ""
					if restricted {
						rules = filepath.Join(t.TempDir(), "authz")
						if e := os.WriteFile(rules, []byte("[/]\n* = r\n[basic:/tags]\n* =\n"), 0o600); e != nil {
							t.Fatal(e)
						}
					}
					start := servers.StartDockerServers
					if anonymous {
						start = servers.StartAnonymousDockerServers
					}
					a := start(t, root, servers.DockerOptions{DisableV2: v1, AuthzFile: rules})
					g := httptest.NewServer(&Handler{ParentPath: root, MountPath: "/svn", DisableV2: v1, AuthzFile: rules, User: func(r *http.Request) string { user, _, _ := r.BasicAuth(); return user }})
					defer g.Close()
					probes := make([]probe, 0, 41)
					probes = append(probes, []probe{
						{"PROPFIND", "basic/!svn/rvr/4/missing", "", "0"},
						{"PROPFIND", "basic/!svn/vcc/default", `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`, "0"},
						{"GET", "basic/missing", "", ""},
						{"REPORT", "basic/!svn/bc/4", `<S:get-locations xmlns:S="svn:"/>`, ""},
						{"REPORT", "basic/!svn/bc/4", `<S:update-report xmlns:S="svn:"/>`, ""},
						{"REPORT", "basic/!svn/bc/4", `<S:unknown-report xmlns:S="svn:"/>`, ""},
						{"PROPFIND", "basic/trunk/README.txt", `<D:propfind xmlns:D="DAV:"><D:prop><D:lockdiscovery/></D:prop></D:propfind>`, "0"},
						{"OPTIONS", "basic", `<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`, ""},
						{"OPTIONS", "basic/trunk/README.txt", "", ""},
						{"PROPFIND", "basic", "", "1"},
						{"PROPFIND", "basic/trunk/README.txt", `<propfind xmlns="DAV:"><propname/></propfind>`, "0"},
						{"PROPFIND", "basic/trunk", `<propfind xmlns="DAV:"><prop><version-name/><no-such/></prop></propfind>`, "0"},
						{"GET", "basic/trunk/README.txt", "", ""},
						{"HEAD", "basic/!svn/rvr/4/trunk/README.txt", "", ""},
						{"GET", "basic/!svn/ver/3/trunk/README.txt", "", ""},
						{"PROPFIND", "unicode/trunk", "", "1"},
						{"PROPFIND", "basic/!svn/rvr/22/trunk", "", "0"},
						{"PROPFIND", "binary/trunk/data.bin", "", "0"},
						{"PROPFIND", "props/trunk", "", "1"},
						{"PROPFIND", "props/!svn/bc/2/trunk/props.txt", "", "0"},
						{"PROPFIND", "props/!svn/bc/2/trunk/props.txt", `<D:propfind xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><D:prop><C:custom:text/></D:prop></D:propfind>`, "0"},
						{"GET", "binary/trunk/data.bin", "", ""},
						{"REPORT", "basic/!svn/bc/3", `<S:get-deleted-rev-report xmlns:S="svn:"><S:path>trunk/run.sh</S:path><S:peg-revision>3</S:peg-revision><S:end-revision>4</S:end-revision></S:get-deleted-rev-report>`, ""},
						{"REPORT", "basic", `<S:get-locks-report xmlns:S="svn:" depth="infinity"/>`, ""},
						{"REPORT", "props/!svn/bc/3", `<S:inherited-props-report xmlns:S="svn:"><S:revision>3</S:revision><S:path>trunk/props.txt</S:path></S:inherited-props-report>`, ""},
					}...)
					endpoint := "basic/!svn/me"
					if v1 {
						endpoint = "basic/!svn/vcc/default"
					}
					for _, bulk := range []string{"true", "false"} {
						body := `<S:update-report xmlns:S="svn:" send-all="` + bulk + `"><S:src-path>/svn/basic/trunk</S:src-path><S:depth>infinity</S:depth><S:entry rev="1" start-empty="true"/></S:update-report>`
						probes = append(probes, probe{"REPORT", endpoint, body, ""})
					}
					for _, p := range []string{"rvr/4/trunk/README.txt", "rev/3", "bc/3/trunk", "bln/3", "vcc/default", "ver/3/trunk/README.txt", "me"} {
						probes = append(probes, probe{"PROPFIND", "basic/!svn/" + p, "", "0"})
					}
					for _, s := range []string{
						`<S:log-report xmlns:S="svn:"><S:start-revision>4</S:start-revision><S:end-revision>0</S:end-revision><S:include-merged-revisions/><S:discover-changed-paths/><S:path/></S:log-report>`,
						`<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-04T01:00:00.000000Z</D:creationdate></S:dated-rev-report>`,
						`<S:get-locations xmlns:S="svn:"><S:path>trunk/file.txt</S:path><S:peg-revision>4</S:peg-revision><S:location-revision>2</S:location-revision></S:get-locations>`,
						`<S:get-location-segments xmlns:S="svn:"><S:path>trunk/file.txt</S:path><S:peg-revision>4</S:peg-revision></S:get-location-segments>`,
						`<S:file-revs-report xmlns:S="svn:"><S:path>trunk/file.txt</S:path><S:start-revision>0</S:start-revision><S:end-revision>4</S:end-revision></S:file-revs-report>`,
						`<S:mergeinfo-report xmlns:S="svn:"><S:revision>4</S:revision><S:inherit>explicit</S:inherit><S:path>branches/feature</S:path></S:mergeinfo-report>`,
						`<S:list-report xmlns:S="svn:"><S:path>trunk</S:path><S:revision>4</S:revision><S:depth>infinity</S:depth><S:prop>DAV:allprop</S:prop></S:list-report>`,
					} {
						p := "mergeinfo/!svn/bc/4"
						if strings.Contains(s, "dated-rev") {
							p = "mergeinfo/!svn/vcc/default"
						}
						probes = append(probes, probe{"REPORT", p, s, ""})
					}
					for _, p := range probes {
						t.Run(p.method+"/"+p.path, func(t *testing.T) {
							labels := []string{""}
							if p.path == "basic/!svn/vcc/default" && p.body != "" {
								labels = append(labels, "3")
							}
							for _, label := range labels {
								want := p.run(t, a.HTTPURL, anonymous, label)
								got := p.run(t, g.URL+"/svn/", anonymous, label)
								// gosvn-httpd intentionally adds CSP sandbox + nosniff on raw
								// GET/HEAD responses (not svndiff delta responses); documented
								// in docs/conformance.md.
								if (p.method == "GET" || p.method == "HEAD") && got.status == http.StatusOK && got.headers.Get("Content-Type") != "application/vnd.svn-svndiff" {
									if got.headers.Get("Content-Security-Policy") != "sandbox" {
										t.Errorf("Label=%q missing Content-Security-Policy: sandbox on Go response", label)
									}
									if got.headers.Get("X-Content-Type-Options") != "nosniff" {
										t.Errorf("Label=%q missing X-Content-Type-Options: nosniff on Go response", label)
									}
									got.headers.Del("Content-Security-Policy")
									got.headers.Del("X-Content-Type-Options")
								}
								if !reflect.DeepEqual(got, want) {
									t.Errorf("Label=%q Apache: %+v\nGo: %+v", label, want, got)
								}
							}
						})
					}
					if !restricted && anonymous {
						t.Run("Conformance", func(t *testing.T) { runReads(t, a.HTTPURL+"basic") })
					}
					if !restricted && !anonymous {
						cli(t, root, a.HTTPURL, v1)
					}
				})
			}
		}
	}
}

func startCLI(t *testing.T, root string, v1 bool) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gosvn-httpd")
	if out, e := exec.Command("go", "build", "-o", bin, "../../cmd/gosvn-httpd").CombinedOutput(); e != nil { //nolint:gosec // integration test builds local gosvn-httpd binary
		t.Fatal(e, string(out))
	}
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	addr := l.Addr().String()
	if e = l.Close(); e != nil {
		t.Fatal(e)
	}
	users, rules := bin+".users", bin+".authz"
	if e = os.WriteFile(users, []byte("fixture:{SHA}Uc/zwfC8WfYYfnBAzBKk6bHsp6o=\n"), 0o600); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(rules, []byte("[/]\nfixture = rw\n"), 0o600); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(bin, "--listen", addr, "--parent-path", root, "--authz-file", rules, "--password-file", users, fmt.Sprintf("--disable-v2=%t", v1)) //nolint:gosec // integration test invokes test-built gosvn-httpd binary
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for range 100 {
		c, e := net.DialTimeout("tcp", addr, time.Second)
		if e == nil {
			_ = c.Close()
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	return "http://" + addr + "/"
}

func cli(t *testing.T, root, oracle string, v1 bool) {
	t.Helper()
	baseURL := startCLI(t, root, v1)
	run := func(base string) []string {
		dir := t.TempDir()
		commands := []string{
			"checkout @basic wc",
			"update -r 2 wc",
			"status -u wc",
			"update wc",
			"switch --ignore-ancestry @basic/branches wc/trunk",
			"diff -r 2:4 @basic",
			"log -v @basic",
			"log -g -v @mergeinfo",
			"blame @basic/trunk/README.txt",
			"ls -R @unicode",
			"cat @basic/trunk/README.txt",
			"info @basic/trunk/README.txt",
			"propget svn:eol-style @basic/trunk/README.txt",
			"proplist -v @basic/trunk/README.txt",
			"mergeinfo @mergeinfo/trunk @mergeinfo/branches/feature",
		}
		outputs := make([]string, 0, len(commands))
		for _, args := range commands {
			argv := append([]string{"--non-interactive", "--no-auth-cache", "--username", "fixture", "--password", "fixture", "--config-dir", "cfg"}, strings.Fields(strings.ReplaceAll(args, "@", base))...)
			c := exec.Command("svn", argv...) //nolint:gosec // integration test invokes local svn
			c.Dir = dir
			c.Env = append(os.Environ(), "LC_ALL=C")
			out, e := c.CombinedOutput()
			if e != nil {
				t.Fatalf("%s: %v: %s", args, e, out)
			}
			// libsvn_wc/status.c:1954 emits remote status from an APR hash.
			// Only the path rows vary in order; keep the revision footer last.
			if args == "status -u wc" {
				lines := bytes.SplitAfter(out, []byte("\n"))
				if len(lines) > 2 {
					slices.SortFunc(lines[:len(lines)-2], bytes.Compare)
					out = bytes.Join(lines, nil)
				}
			}
			// The two independently allocated listeners have different repository URLs.
			outputs = append(outputs, args+"\n"+strings.ReplaceAll(string(out), base, "@"))
		}
		return outputs
	}
	want, got := run(oracle), run(baseURL)
	for i := range want {
		if want[i] != got[i] {
			t.Errorf("Apache: %s\nGo: %s", want[i], got[i])
		}
	}
}
