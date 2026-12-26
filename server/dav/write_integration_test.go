//go:build integration

package dav

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/radav/davxml"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func TestCLICommit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX hooks")
	}
	root := loadDumps(t)
	u := startCLI(t, root, false) + "basic"
	dir := t.TempDir()
	if e := os.WriteFile(filepath.Join(dir, "f"), []byte("content"), 0o644); e != nil {
		t.Fatal(e)
	}
	for _, args := range []string{"svn mkdir @/new -m mkdir", "svn import f @/new/f -m import", "svn cp @/new @/copy -m copy", "svn mv @/copy/f @/copy/g -m move", "svn rm @/copy -m delete", "svn checkout @/new wc", "svn propset custom:key val wc/f", "svn commit wc -m props", "svnmucc -m batch mkdir @/batch put f @/batch/f propset custom:p val @/batch/f"} {
		a := strings.Fields(strings.ReplaceAll(args, "@", u))
		c := exec.Command(a[0], append([]string{"--non-interactive", "--username", "fixture", "--password", "fixture", "--config-dir", "cfg"}, a[1:]...)...) //nolint:gosec // integration test invokes local svn/svnmucc
		c.Dir = dir
		if out, e := c.CombinedOutput(); e != nil {
			t.Fatalf("%s: %v: %s", args, e, out)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "basic/hooks/pre-commit"), []byte("#!/bin/sh\necho 'blocked <message> &' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("svn", "mkdir", u+"/blocked", "-m", "blocked", "--non-interactive", "--username", "fixture", "--password", "fixture", "--config-dir", "cfg") //nolint:gosec // integration test invokes local svn
	c.Dir = dir
	if out, e := c.CombinedOutput(); e == nil || !bytes.Contains(out, []byte("blocked <message> &")) {
		t.Fatalf("pre-commit: %v: %s", e, out)
	}
}

func TestApacheCommit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX hooks")
	}
	roots := []string{loadDumps(t), loadDumps(t)}
	if err := filepath.Walk(roots[0], func(p string, i os.FileInfo, e error) error {
		if e != nil {
			return e
		}
		return os.Chmod(p, i.Mode()|0o666) //nolint:gosec // test repository under t.TempDir()
	}); err != nil {
		t.Fatal(err)
	}
	rules := filepath.Join(t.TempDir(), "authz")
	if err := os.WriteFile(rules, []byte("[/]\nfixture = rw\n[basic:/tags]\nfixture = r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := servers.StartDockerServers(t, roots[0], servers.DockerOptions{AuthzFile: rules})
	g := httptest.NewServer(&Handler{ParentPath: roots[1], MountPath: "/svn", AuthzFile: rules, User: func(*http.Request) string { return "fixture" }})
	defer g.Close()
	date := regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d+Z`)
	var want []result
	var dump []byte
	for i, base := range []string{a.HTTPURL + "basic", g.URL + "/svn/basic"} {
		repo := filepath.Join(roots[i], "basic")
		readmeURL, err := svnpath.DirentToFileURL(filepath.Join(repo, "trunk/README.txt"))
		if err != nil {
			t.Fatal(err)
		}
		out, e := exec.CommandContext(t.Context(), "svn", "info", "--xml", readmeURL).Output() //nolint:gosec // integration test invokes local svn
		if e != nil {
			t.Fatal(e)
		}
		_, afterToken, _ := strings.Cut(string(out), "<token>")
		token, _, _ := strings.Cut(afterToken, "</token>")
		txn := ""
		index := 0
		do := func(method, p, body string, h ...string) {
			t.Helper()
			expand := func(s string) string { return strings.NewReplacer("@", base, "$", txn, "#", token).Replace(s) }
			r, reqErr := http.NewRequest(method, expand("@"+p), strings.NewReader(expand(body)))
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			r.SetBasicAuth("fixture", "fixture")
			r.Header.Set("User-Agent", "SVN/1.15.0")
			r.Header.Set("Accept-Encoding", "identity")
			if body != "" {
				r.Header.Set("Content-Type", "text/xml")
			}
			for j := 0; j < len(h); j += 2 {
				r.Header.Set(h[j], expand(h[j+1]))
			}
			resp, reqErr := http.DefaultClient.Do(r)
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			defer resp.Body.Close()
			data, reqErr := io.ReadAll(resp.Body)
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			hdr := http.Header{}
			if v := resp.Header.Get("Lock-Token"); v != "" {
				token = strings.Trim(v, "<>")
				hdr.Set("Lock-Token", strings.ReplaceAll(v, token, "TOKEN"))
			}
			for _, key := range []string{davxml.LockOwner, davxml.CreationDate} {
				if v := resp.Header.Get(key); v != "" {
					hdr.Set(key, date.ReplaceAllString(v, "DATE"))
				}
			}
			for _, key := range []string{"SVN-Txn-Name", "SVN-VTxn-Name", "X-SVN-Result-Fulltext-MD5", "Location"} {
				if v := resp.Header.Get(key); v != "" {
					hdr.Set(key, strings.ReplaceAll(v, base, "@"))
				}
			}
			if method == "POST" {
				txn = hdr.Get("SVN-Txn-Name")
				if txn == "" {
					txn = hdr.Get("SVN-VTxn-Name")
				}
				if txn == "" {
					t.Fatalf("POST %d: %s", resp.StatusCode, data)
				}
			}
			x := result{status: resp.StatusCode, headers: hdr}
			if resp.StatusCode >= 400 && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
				x.body = regexp.MustCompile(`<address>.*</address>\n`).ReplaceAllString(string(data), "")
			}
			if strings.Contains(resp.Header.Get("Content-Type"), "xml") && len(data) > 0 {
				var doc tree
				if reqErr = davxml.PropertyDecoder(data).Decode(&doc); reqErr != nil {
					t.Fatal(reqErr, string(data))
				}
				x.body = strings.ReplaceAll(date.ReplaceAllString(doc.canonical(), "DATE"), token, "TOKEN")
				// The one-hour timeout is reported in whole seconds remaining after the hook.
				if method == "LOCK" {
					x.body = strings.Replace(x.body, "Second-3599", "Second-3600", 1)
				}
			}
			if i == 0 {
				want = append(want, x)
			} else if !reflect.DeepEqual(want[index], x) {
				t.Errorf("%s %s Apache %+v Go %+v", method, p, want[index], x)
			}
			index++
		}
		const post = "application/vnd.svn-skel"
		const merge = `<D:merge xmlns:D="DAV:" xmlns:S="svn:"><D:source><D:href>/svn/basic/!svn/txn/$</D:href></D:source><D:no-auto-merge/><D:no-checkout/>`
		const tx = "/!svn/txr/$"
		const patch = `<D:propertyupdate xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><D:set><D:prop><C:test>value</C:test></D:prop></D:set></D:propertyupdate>`
		do("PROPPATCH", "/!svn/rev/4", patch)
		if e = os.WriteFile(filepath.Join(repo, "hooks/pre-revprop-change"), []byte("#!/bin/sh\necho 'no <way> &' >&2\nexit 1\n"), 0o755); e != nil {
			t.Fatal(e)
		}
		do("PROPPATCH", "/!svn/rev/4", patch)
		if e = os.WriteFile(filepath.Join(repo, "hooks/pre-revprop-change"), []byte("#!/bin/sh\nexit 0\n"), 0o755); e != nil {
			t.Fatal(e)
		}
		do("PROPPATCH", "/!svn/rev/4", patch)
		do("PROPPATCH", "/!svn/rev/4", strings.NewReplacer("custom/", "svn/", "C:test", "C:date", "value", "Sat May 10 12:12:31 2008").Replace(patch))
		const cas = `<D:propertyupdate xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/" xmlns:V="http://subversion.tigris.org/xmlns/dav/"><D:set><D:prop><C:test V:absent="1"><V:old-value>wrong</V:old-value></C:test></D:prop></D:set></D:propertyupdate>`
		do("PROPPATCH", "/!svn/rev/4", cas)
		do("PROPPATCH", "/!svn/rev/4", strings.Replace(cas, "wrong", "value", 1))
		// posts/create_txn.c:84-99 doesn't apply the client property-name grammar.
		do("POST", "/!svn/me", "(create-txn-with-props (8 odd name value))", "Content-Type", post)
		do("DELETE", "/!svn/txn/$", "")
		do("POST", "/!svn/me", "(create-txn)", "Content-Type", post, "SVN-VTxn-Name", "test-id")
		do("PROPPATCH", "/!svn/vtxn/$", patch)
		do("PROPPATCH", "/!svn/vtxn/$", strings.ReplaceAll(strings.Replace(patch, "custom/", "svn/", 1), "C:test", "C:author"))
		do("MKCOL", "/!svn/vtxr/$/temp", "")
		do("PROPFIND", "/!svn/vtxn/$", `<D:propfind xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><D:prop><C:test/></D:prop></D:propfind>`, "Depth", "0")
		do("PROPFIND", "/!svn/vtxr/$/temp", "", "Depth", "0")
		do("PROPFIND", "/!svn/vtxr/$/trunk/run.sh", "", "Depth", "0")
		do("PROPFIND", "/!svn/vtxr/$/trunk/README.txt", "", "Depth", "0")
		do("PUT", "/!svn/vtxr/$/temp/f", "hello", "X-SVN-Result-Fulltext-MD5", "900150983cd24fb0d6963f7d28e17f72")
		do("PUT", "/!svn/vtxr/$/temp/f", "hello", "X-SVN-Base-Fulltext-MD5", "900150983cd24fb0d6963f7d28e17f72")
		do("COPY", "/trunk", "", "Destination", "@/!svn/vtxr/$/public", "Depth", "0")
		do("COPY", "/!svn/bc/4/trunk", "", "Destination", "@/!svn/vtxr/$/baseline", "Depth", "infinity")
		do("MKCOL", "/!svn/vtxr/$/trunk/child", "")
		do("PROPPATCH", "/!svn/vtxr/$/trunk", patch, "X-SVN-Version-Name", "2")
		do("DELETE", "/!svn/vtxn/$", "")
		do("POST", "/!svn/me", "(create-txn-with-props (svn:log test svn:txn-user-agent agent))", "Content-Type", post)
		do("MKCOL", tx+"/tags/no", "")
		do("MKCOL", tx+"/new", "")
		do("MKCOL", tx+"/new", "")
		do("DELETE", tx+"/absent", "")
		do("COPY", "/!svn/bc/4/trunk", "", "Destination", "@"+tx+"/tags/forbidden", "Depth", "infinity")
		do("PUT", tx+"/new/f", "hello", "Content-Type", "text/plain")
		do("PROPPATCH", tx+"/new/f", patch)
		do("PROPFIND", tx+"/new/f", "", "Depth", "0")
		do("PROPFIND", tx+"/new/f", `<D:propfind xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><D:prop><C:test/><D:getcontentlength/></D:prop></D:propfind>`, "Depth", "0")
		do("COPY", "/!svn/rvr/2/trunk/README.txt", "", "Destination", "@"+tx+"/missing/child", "Overwrite", "F")
		do("COPY", "/!svn/rvr/2/trunk/README.txt", "", "Destination", "@"+tx+"/new/copy", "Overwrite", "F")
		do("DELETE", tx+"/branches", "")
		do("PUT", tx+"/trunk/README.txt", "bad", "X-SVN-Version-Name", "0")
		do("PUT", tx+"/trunk/README.txt", "bad")
		do("PUT", tx+"/trunk/README.txt", "SVN\x00\x00\x00\x03\x01\x03\x83abc", "Content-Type", davxml.Svndiff, "If", "<@/trunk/README.txt> (<#>)", "X-SVN-Result-Fulltext-MD5", "900150983cd24fb0d6963f7d28e17f72")
		do("MERGE", "", merge+`<S:lock-token-list><S:lock><S:lock-path>trunk/README.txt</S:lock-path><S:lock-token>#</S:lock-token></S:lock></S:lock-token-list></D:merge>`, "X-SVN-Options", "release-locks no-merge-response")
		out, e = exec.Command("svn", "info", "--xml", readmeURL).Output() //nolint:gosec // integration test invokes local svn
		if e != nil || bytes.Contains(out, []byte("<lock>")) {
			t.Fatalf("release-locks: %v %s", e, out)
		}
		do("REPORT", "/!svn/rvr/2/missing", `<S:log-report xmlns:S="svn:"><S:start-revision>2</S:start-revision><S:end-revision>0</S:end-revision><S:path/></S:log-report>`)
		do("REPORT", "/!svn/rvr/2/trunk/run.sh", `<S:get-locations xmlns:S="svn:"><S:peg-revision>2</S:peg-revision><S:location-revision>4</S:location-revision><S:path/></S:get-locations>`)
		do("OPTIONS", "/trunk/README.txt/file", "")
		do("PROPFIND", "/trunk/README.txt/file", `<D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/></D:prop></D:propfind>`, "Depth", "0")
		const file = "/trunk/README.txt"
		const lock = `<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner>a &amp; b</D:owner></D:lockinfo>`
		do("REPORT", file, `<S:replay-report xmlns:S="svn:"><S:revision>2</S:revision><S:low-water-mark>0</S:low-water-mark></S:replay-report>`)
		do("REPORT", "/!svn/rev/4", `<S:replay-report xmlns:S="svn:"><S:include-path>trunk</S:include-path><S:low-water-mark>0</S:low-water-mark></S:replay-report>`)
		do("REPORT", "/!svn/rvr/2/trunk", `<S:file-revs-report xmlns:S="svn:"><S:start-revision>0</S:start-revision><S:end-revision>2</S:end-revision><S:path/></S:file-revs-report>`)
		do("REPORT", "/!svn/rev/3", `<S:replay-report xmlns:S="svn:"><S:low-water-mark>0</S:low-water-mark><S:send-deltas>0</S:send-deltas></S:replay-report>`)
		do("REPORT", "/!svn/rev/3", `<S:replay-report xmlns:S="svn:"><S:low-water-mark>0</S:low-water-mark><S:send-deltas>2</S:send-deltas></S:replay-report>`)
		do("LOCK", "/trunk", lock)
		do("LOCK", "/tags", lock)
		do("LOCK", "/missing", lock)
		do("LOCK", file, lock, "X-SVN-Version-Name", "1")
		do("LOCK", file, lock, "X-SVN-Version-Name", "99")
		do("LOCK", file, "")
		do("LOCK", file, lock, "X-SVN-Version-Name", "bad")
		do("LOCK", file, lock, "Depth", "0")
		do("LOCK", file, lock)
		do("LOCK", file, lock, "X-SVN-Options", "lock-steal")
		do("LOCK", file, "", "If", "(<#>)")
		for _, target := range []string{file, "/trunk"} {
			do("POST", "/!svn/me", "(create-txn)", "Content-Type", post)
			do("DELETE", tx+target, "", "If", "<@/trunk/README.txt> (<#>)")
			do("PROPFIND", file, `<D:propfind xmlns:D="DAV:"><D:prop><D:lockdiscovery/></D:prop></D:propfind>`, "Depth", "0")
			if target == file {
				do("PUT", tx+file, "new")
			} else {
				do("MKCOL", tx+target, "", "If", "<@/trunk/README.txt> (<#>)")
				do("PUT", tx+file, "new")
			}
			do("DELETE", "/!svn/txn/$", "")
			do("LOCK", file, lock, "X-SVN-Options", "lock-steal")
		}
		do("UNLOCK", file, "", "Lock-Token", "<#>", "If", "(<opaquelocktoken:wrong>)")
		do("LOCK", file, lock, "X-SVN-Options", "lock-steal")
		do("UNLOCK", file, "")
		do("UNLOCK", file, "", "Lock-Token", "<opaquelocktoken:00000000-0000-0000-0000-000000000001>")
		do("UNLOCK", file, "", "Lock-Token", "<opaquelocktoken:wrong>")
		do("UNLOCK", file, "", "Lock-Token", "<#>", "X-SVN-Options", "lock-break")
		do("UNLOCK", file, "", "Lock-Token", "<#>")
		do("LOCK", file, strings.ReplaceAll(lock, "a &amp; b", "<D:href>http://a/test</D:href>"), "User-Agent", "test", "Timeout", "Second-3600")
		do("LOCK", file, "", "If", "(<#>)", "User-Agent", "test")
		do("UNLOCK", file, "", "Lock-Token", "<#>")
		do("LOCK", file, strings.ReplaceAll(lock, "exclusive", "shared"))
		do("LOCK", file, lock, "Depth", "1")
		do("LOCK", file, lock, "If", strings.Repeat("(<opaquelocktoken:wrong>) ", 350))
		for _, hook := range []string{"pre-lock", "post-lock", "pre-unlock", "post-unlock"} {
			name := filepath.Join(repo, "hooks", hook)
			if e = os.WriteFile(name, []byte("#!/bin/sh\necho rejected >&2\nexit 1\n"), 0o755); e != nil {
				t.Fatal(e)
			}
			if strings.HasSuffix(hook, "-lock") {
				do("LOCK", file, lock)
			} else {
				do("UNLOCK", file, "", "Lock-Token", "<#>")
			}
			if e = os.WriteFile(name, []byte("#!/bin/sh\nexit 0\n"), 0o755); e != nil {
				t.Fatal(e)
			}
		}
		if e = os.WriteFile(filepath.Join(repo, "hooks/post-commit"), []byte("#!/bin/sh\necho warning >&2\nexit 1\n"), 0o755); e != nil {
			t.Fatal(e)
		}
		do("POST", "/!svn/me", "(create-txn)", "Content-Type", post)
		do("PUT", tx+"/new/f", "first")
		first := txn
		do("POST", "/!svn/me", "(create-txn)", "Content-Type", post)
		do("PUT", tx+"/new/f", "second")
		do("MERGE", "", merge+"</D:merge>")
		txn = first
		do("MERGE", "", merge+"</D:merge>")
		do("DELETE", "/!svn/txn/$", "")
		if e = os.WriteFile(filepath.Join(repo, "hooks/pre-commit"), []byte("#!/bin/sh\necho rejected >&2\nexit 1\n"), 0o755); e != nil {
			t.Fatal(e)
		}
		do("POST", "/!svn/me", "(create-txn)", "Content-Type", post)
		do("MKCOL", tx+"/reject", "")
		do("MERGE", "", merge+"</D:merge>")
		data, e := exec.Command("svnadmin", "dump", "-q", "-r5:HEAD", "--incremental", repo).Output() //nolint:gosec // integration test invokes local svnadmin
		if e != nil {
			t.Fatal(e)
		}
		data = date.ReplaceAll(data, []byte("DATE"))
		if i == 0 {
			dump = data
		} else if !bytes.Equal(dump, data) {
			t.Errorf("Apache dump %s\nGo %s", dump, data)
		}
	}
}

// TestHTTPv1ImportAndSpecialPathsCLI verifies two Apache cmdline basic_tests.py
// scenarios directly against gosvn-httpd with the native svn CLI:
//  1. `svn import` into an empty r0 repository over HTTPv1 (DisableV2: true),
//     which sends `CHECKOUT /!svn/vcc/default` with `<D:apply-to-version/>`.
//  2. `svn mkdir` of special folder names containing colons and backslashes
//     (`c:hi`, `c:\hi` as in Apache basic_tests.py 38).
func TestHTTPv1ImportAndSpecialPathsCLI(t *testing.T) {
	svnBin, err := exec.LookPath("svn")
	if err != nil {
		t.Skip("svn not installed")
	}
	svnadminBin, err := exec.LookPath("svnadmin")
	if err != nil {
		t.Skip("svnadmin not installed")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "r")
	if out, createErr := exec.CommandContext(t.Context(), svnadminBin, "create", repo).CombinedOutput(); createErr != nil { //nolint:gosec // integration test invokes local svnadmin
		t.Fatalf("svnadmin create: %v\n%s", createErr, out)
	}
	srv := httptest.NewServer(&Handler{ParentPath: root, DisableV2: true})
	t.Cleanup(srv.Close)

	importDir := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(importDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(importDir, "sub", "file.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runSVN := func(args ...string) string {
		t.Helper()
		full := append([]string{"--non-interactive", "--no-auth-cache"}, args...)
		out, runErr := exec.CommandContext(t.Context(), svnBin, full...).CombinedOutput() //nolint:gosec // integration test invokes local svn
		if runErr != nil {
			t.Fatalf("svn %v: %v\n%s", full, runErr, out)
		}
		return string(out)
	}

	baseURL := srv.URL + "/r"
	runSVN("import", "-m", "initial import over HTTPv1", importDir, baseURL)
	runSVN("mkdir", "-m", "colon folder", baseURL+"/c:hi")
	runSVN("mkdir", "-m", "backslash folder", baseURL+"/c:%5Chi")
	listing := runSVN("ls", baseURL)
	for _, want := range []string{"sub/", "c:hi/", `c:\hi/`} {
		if !strings.Contains(listing, want) {
			t.Errorf("svn ls missing %q:\n%s", want, listing)
		}
	}
	if runtime.GOOS != "windows" {
		wcDir := filepath.Join(t.TempDir(), "wc")
		runSVN("checkout", baseURL+"/c:%5Chi", wcDir)
		runSVN("mkdir", "-m", "nested folder", baseURL+"/c:%5Chi/nested")
		runSVN("update", wcDir)
		if info, statErr := os.Stat(filepath.Join(wcDir, "nested")); statErr != nil || !info.IsDir() {
			t.Fatalf("expected nested dir after checkout/update of backslash path: err=%v", statErr)
		}
	}
}
