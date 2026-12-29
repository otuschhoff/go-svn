package dav

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestUpdateEditorRepositoryPathMapping(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		ed   updateEditor
		path string
		want string
	}{
		{
			name: "regular-root-update",
			ed:   updateEditor{dst: "trunk"},
			path: "sub/file.txt",
			want: "trunk/sub/file.txt",
		},
		{
			name: "switched-single-file-target-leaves-anchor-unpolluted",
			ed: updateEditor{
				dst:    "",
				target: "iota",
				links:  map[string]string{"iota": "A/D/gamma"},
			},
			path: "",
			want: "",
		},
		{
			name: "switched-single-file-target-maps-operand",
			ed: updateEditor{
				dst:    "",
				target: "iota",
				links:  map[string]string{"iota": "A/D/gamma"},
			},
			path: "iota",
			want: "A/D/gamma",
		},
		{
			name: "switched-wc-root-propagates-to-descendants",
			ed: updateEditor{
				dst:   "trunk",
				links: map[string]string{"": "branches/b1"},
			},
			path: "A/B/lambda",
			want: "branches/b1/A/B/lambda",
		},
		{
			name: "nested-switch-overrides-switched-ancestor",
			ed: updateEditor{
				dst: "trunk",
				links: map[string]string{
					"A/B":        "branches/b1",
					"A/B/lambda": "tags/t1/lambda",
				},
			},
			path: "A/B/lambda",
			want: "tags/t1/lambda",
		},
		{
			name: "mixed-rev-child-inherits-switched-parent",
			ed: updateEditor{
				dst:   "trunk",
				links: map[string]string{"A/B": "branches/b1"},
			},
			path: "A/B/E/alpha",
			want: "branches/b1/E/alpha",
		},
		{
			name: "subtree-switched-to-repository-root",
			ed: updateEditor{
				dst:   "trunk",
				links: map[string]string{"sub": ""},
			},
			path: "sub/iota",
			want: "iota",
		},
		{
			name: "sibling-prefix-does-not-alias-linked-dir",
			ed: updateEditor{
				dst:   "trunk",
				links: map[string]string{"a": "branches/a"},
			},
			path: "ab/file.txt",
			want: "trunk/ab/file.txt",
		},
		{
			name: "switch-with-target-telescopes-subtree-and-dirname-anchor",
			ed: updateEditor{
				dst:      "branches",
				target:   "B",
				switched: true,
				links:    map[string]string{"B": "branches/B2"},
			},
			path: "B/E/alpha",
			want: "branches/B2/E/alpha",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.ed.repositoryPath(tc.path); got != tc.want {
				t.Fatalf("repositoryPath(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestHTTPv1SkeltaSwitchedTargetUpdateReportParity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	const (
		iotaR1  = "This is the file 'iota'.\n"
		gammaR1 = "This is the file 'gamma'.\n"
		gammaR2 = "Modified gamma in r2.\n"
		alphaR1 = "This is the file 'alpha'.\n"
		alphaR2 = "Modified alpha on branch in r2.\n"
	)

	// r1: /iota, /A/B/E/alpha, /A/D/gamma, /branches/B_alt/E/alpha.
	txn1, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r1, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/A", "/A/B", "/A/B/E", "/A/D", "/branches", "/branches/B_alt", "/branches/B_alt/E"} {
		if err = r1.MakeDir(ctx, dir); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"/iota":                   iotaR1,
		"/A/D/gamma":              gammaR1,
		"/A/B/E/alpha":            alphaR1,
		"/branches/B_alt/E/alpha": alphaR1,
	} {
		if err = r1.MakeFile(ctx, path); err != nil {
			t.Fatal(err)
		}
		if err = r1.ApplyText(ctx, path, strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = repo.CommitTxn(ctx, txn1, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	// r2: modify /A/D/gamma and /branches/B_alt/E/alpha while /iota stays untouched.
	txn2, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/A/D/gamma", strings.NewReader(gammaR2)); err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/branches/B_alt/E/alpha", strings.NewReader(alphaR2)); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn2, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{RootPath: repoDir, MountPath: "/svn", DisableV2: true}

	hexMD5 := func(s string) string {
		sum := md5.Sum([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	hexSHA1 := func(s string) string {
		sum := sha1.Sum([]byte(s))
		return hex.EncodeToString(sum[:])
	}

	// 1. Forward skelta update of switched single-file target (switch_tests.py #5):
	//    <S:update-target>iota</S:update-target> + <S:entry linkpath="/A/D/gamma"/>
	//    must:
	//    - omit <D:checked-in> on the root <S:open-directory> (update.c:431-434)
	//    - emit <D:checked-in><D:href>/svn/!svn/ver/2/A/D/gamma</D:href></D:checked-in> on iota
	//    - emit gamma's r1 base MD5, r2 SHA1, and r2 target MD5 so GET /svn/!svn/ver/2/A/D/gamma matches.
	fwdBody := `<S:update-report xmlns:S="svn:">` +
		`<S:include-props>yes</S:include-props>` +
		`<S:src-path>/svn</S:src-path>` +
		`<S:target-revision>2</S:target-revision>` +
		`<S:update-target>iota</S:update-target>` +
		`<S:depth>unknown</S:depth>` +
		`<S:entry rev="1" depth="infinity"></S:entry>` +
		`<S:entry rev="1" depth="infinity" linkpath="/A/D/gamma"></S:entry>` +
		`</S:update-report>`
	fwdRec := httptest.NewRecorder()
	h.ServeHTTP(fwdRec, httptest.NewRequestWithContext(ctx, "REPORT", "/svn/!svn/vcc/default", strings.NewReader(fwdBody)))
	if fwdRec.Code != http.StatusOK {
		t.Fatalf("forward switched-file REPORT status = %d, body = %s", fwdRec.Code, fwdRec.Body.String())
	}
	fwdXML := fwdRec.Body.String()
	if !strings.Contains(fwdXML, `<S:open-directory rev="1"><S:open-file name="iota" rev="1">`) {
		t.Fatalf("expected root <S:open-directory> without <D:checked-in> when update-target is set, got:\n%s", fwdXML)
	}
	if strings.Contains(fwdXML, `/!svn/ver/1/iota`) {
		t.Fatalf("switched file leaked unswitched /iota checked-in URL:\n%s", fwdXML)
	}
	for _, wantFrag := range []string{
		`<D:checked-in><D:href>/svn/!svn/ver/2/A/D/gamma</D:href></D:checked-in>`,
		`base-checksum="` + hexMD5(gammaR1) + `"`,
		`sha1-checksum="` + hexSHA1(gammaR2) + `"`,
		`<V:md5-checksum>` + hexMD5(gammaR2) + `</V:md5-checksum>`,
	} {
		if !strings.Contains(fwdXML, wantFrag) {
			t.Fatalf("forward switched-file REPORT missing %q:\n%s", wantFrag, fwdXML)
		}
	}

	// Verify fetching the advertised checked-in URL yields exact gammaR2 bytes matching the MD5.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/svn/!svn/ver/2/A/D/gamma", nil))
	if getRec.Code != http.StatusOK || getRec.Body.String() != gammaR2 {
		t.Fatalf("GET /svn/!svn/ver/2/A/D/gamma = (%d, %q), want (200, %q)", getRec.Code, getRec.Body.String(), gammaR2)
	}

	// 2. Reverse skelta update of switched single-file target back to r1 (switch_tests.py #6).
	revBody := `<S:update-report xmlns:S="svn:">` +
		`<S:include-props>yes</S:include-props>` +
		`<S:src-path>/svn</S:src-path>` +
		`<S:target-revision>1</S:target-revision>` +
		`<S:update-target>iota</S:update-target>` +
		`<S:depth>unknown</S:depth>` +
		`<S:entry rev="2" depth="infinity"></S:entry>` +
		`<S:entry rev="2" depth="infinity" linkpath="/A/D/gamma"></S:entry>` +
		`</S:update-report>`
	revRec := httptest.NewRecorder()
	h.ServeHTTP(revRec, httptest.NewRequestWithContext(ctx, "REPORT", "/svn/!svn/vcc/default", strings.NewReader(revBody)))
	if revRec.Code != http.StatusOK {
		t.Fatalf("reverse switched-file REPORT status = %d, body = %s", revRec.Code, revRec.Body.String())
	}
	revXML := revRec.Body.String()
	for _, wantFrag := range []string{
		`<D:checked-in><D:href>/svn/!svn/ver/1/A/D/gamma</D:href></D:checked-in>`,
		`base-checksum="` + hexMD5(gammaR2) + `"`,
		`sha1-checksum="` + hexSHA1(gammaR1) + `"`,
		`<V:md5-checksum>` + hexMD5(gammaR1) + `</V:md5-checksum>`,
	} {
		if !strings.Contains(revXML, wantFrag) {
			t.Fatalf("reverse switched-file REPORT missing %q:\n%s", wantFrag, revXML)
		}
	}

	// 3. Switched directory target (<S:src-path>/svn/A</S:src-path>, <S:update-target>B</S:update-target>,
	//    <S:entry linkpath="/branches/B_alt"/>) maps nested descendants (/branches/B_alt/E/alpha).
	dirBody := `<S:update-report xmlns:S="svn:">` +
		`<S:include-props>yes</S:include-props>` +
		`<S:src-path>/svn/A</S:src-path>` +
		`<S:target-revision>2</S:target-revision>` +
		`<S:update-target>B</S:update-target>` +
		`<S:depth>unknown</S:depth>` +
		`<S:entry rev="1" depth="infinity"></S:entry>` +
		`<S:entry rev="1" depth="infinity" linkpath="/branches/B_alt"></S:entry>` +
		`</S:update-report>`
	dirRec := httptest.NewRecorder()
	h.ServeHTTP(dirRec, httptest.NewRequestWithContext(ctx, "REPORT", "/svn/!svn/vcc/default", strings.NewReader(dirBody)))
	if dirRec.Code != http.StatusOK {
		t.Fatalf("switched-dir REPORT status = %d, body = %s", dirRec.Code, dirRec.Body.String())
	}
	dirXML := dirRec.Body.String()
	for _, wantFrag := range []string{
		`<S:open-directory rev="1"><S:open-directory name="B" rev="1"><D:checked-in><D:href>/svn/!svn/ver/2/branches/B_alt</D:href></D:checked-in>`,
		`<S:open-file name="alpha" rev="1"><D:checked-in><D:href>/svn/!svn/ver/2/branches/B_alt/E/alpha</D:href></D:checked-in>`,
		`<V:md5-checksum>` + hexMD5(alphaR2) + `</V:md5-checksum>`,
	} {
		if !strings.Contains(dirXML, wantFrag) {
			t.Fatalf("switched-dir REPORT missing %q:\n%s", wantFrag, dirXML)
		}
	}

	// 4. Untargeted root update (<S:src-path>/svn</S:src-path>, no <S:update-target>)
	//    with both a switched file (iota -> /A/D/gamma) and a switched directory
	//    (A/B -> /branches/B_alt) retains <D:checked-in> on the root <S:open-directory>
	//    and maps both switched subtrees accurately.
	rootLinkBody := `<S:update-report xmlns:S="svn:">` +
		`<S:include-props>yes</S:include-props>` +
		`<S:src-path>/svn</S:src-path>` +
		`<S:target-revision>2</S:target-revision>` +
		`<S:depth>unknown</S:depth>` +
		`<S:entry rev="1" depth="infinity"></S:entry>` +
		`<S:entry rev="1" depth="infinity" linkpath="/branches/B_alt">A/B</S:entry>` +
		`<S:entry rev="1" depth="infinity" linkpath="/A/D/gamma">iota</S:entry>` +
		`</S:update-report>`
	rootRec := httptest.NewRecorder()
	h.ServeHTTP(rootRec, httptest.NewRequestWithContext(ctx, "REPORT", "/svn/!svn/vcc/default", strings.NewReader(rootLinkBody)))
	if rootRec.Code != http.StatusOK {
		t.Fatalf("untargeted switched-subtree REPORT status = %d, body = %s", rootRec.Code, rootRec.Body.String())
	}
	rootXML := rootRec.Body.String()
	for _, wantFrag := range []string{
		`<S:open-directory rev="1"><D:checked-in><D:href>/svn/!svn/ver/2/</D:href></D:checked-in>`,
		`<S:open-file name="alpha" rev="1"><D:checked-in><D:href>/svn/!svn/ver/2/branches/B_alt/E/alpha</D:href></D:checked-in>`,
		`<S:open-file name="iota" rev="1"><D:checked-in><D:href>/svn/!svn/ver/2/A/D/gamma</D:href></D:checked-in>`,
	} {
		if !strings.Contains(rootXML, wantFrag) {
			t.Fatalf("untargeted switched-subtree REPORT missing %q:\n%s", wantFrag, rootXML)
		}
	}

	// 5. Malformed top-level linkpath without <S:update-target> is rejected with
	//    E165004 (ErrReposBadRevisionReport) before writing a 200 OK header.
	badRootLink := `<S:update-report xmlns:S="svn:">` +
		`<S:src-path>/svn/A/B</S:src-path>` +
		`<S:target-revision>2</S:target-revision>` +
		`<S:entry rev="1" depth="infinity" linkpath="/branches/B_alt"></S:entry>` +
		`</S:update-report>`
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, httptest.NewRequestWithContext(ctx, "REPORT", "/svn/!svn/vcc/default", strings.NewReader(badRootLink)))
	if badRec.Code != http.StatusInternalServerError || !strings.Contains(badRec.Body.String(), `errcode="165004"`) {
		t.Fatalf("malformed top-level linkpath = (%d, %s), want (500, errcode=165004)", badRec.Code, badRec.Body.String())
	}
}

func TestHTTPv1SwitchedTargetSVNCLIConformance(t *testing.T) {
	t.Parallel()
	svnBin, err := exec.LookPath("svn")
	if err != nil {
		t.Skip("svn CLI not installed")
	}

	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	srv := httptest.NewServer(&Handler{RootPath: repoDir, MountPath: "/svn", DisableV2: true})
	t.Cleanup(srv.Close)

	url := srv.URL + "/svn"
	runSVN := func(args ...string) {
		t.Helper()
		full := append([]string{"--non-interactive", "--no-auth-cache"}, args...)
		out, runErr := exec.CommandContext(ctx, svnBin, full...).CombinedOutput() //nolint:gosec // local svn CLI test
		if runErr != nil {
			t.Fatalf("svn %v: %v\n%s", full, runErr, out)
		}
	}

	wc1 := filepath.Join(t.TempDir(), "wc1")
	runSVN("co", url, wc1)
	if err = os.MkdirAll(filepath.Join(wc1, "A", "B", "E"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(wc1, "A", "D", "G"), 0o750); err != nil {
		t.Fatal(err)
	}
	filesR1 := map[string]string{
		filepath.Join(wc1, "iota"):              "This is the file 'iota'.\n",
		filepath.Join(wc1, "A", "D", "gamma"):   "This is the file 'gamma'.\n",
		filepath.Join(wc1, "A", "D", "G", "pi"): "This is the file 'pi'.\n",
	}
	for p, content := range filesR1 {
		if err = os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runSVN("add", filepath.Join(wc1, "iota"), filepath.Join(wc1, "A"))
	runSVN("ci", "-m", "r1", wc1)

	wc2 := filepath.Join(t.TempDir(), "wc2")
	runSVN("co", url, wc2)
	runSVN("switch", "--ignore-ancestry", url+"/A/D/gamma", filepath.Join(wc2, "iota"))
	runSVN("switch", "--ignore-ancestry", url+"/A/D/G", filepath.Join(wc2, "A", "B"))

	if err = os.WriteFile(filepath.Join(wc1, "A", "D", "gamma"), []byte("Gamma updated in r2.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(wc1, "A", "D", "G", "pi"), []byte("Pi updated in r2.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runSVN("ci", "-m", "r2", wc1)

	wc2Root, err := os.OpenRoot(wc2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wc2Root.Close() })

	// Reproduce switch_tests.py #5: forward update of switched dir + switched file to HEAD over HTTPv1.
	runSVN("up", filepath.Join(wc2, "A", "B"), filepath.Join(wc2, "iota"))
	gotIota, err := wc2Root.ReadFile("iota")
	if err != nil || string(gotIota) != "Gamma updated in r2.\n" {
		t.Fatalf("wc2/iota after r2 up = (%q, %v), want %q", gotIota, err, "Gamma updated in r2.\n")
	}
	gotPi, err := wc2Root.ReadFile(filepath.Join("A", "B", "pi"))
	if err != nil || string(gotPi) != "Pi updated in r2.\n" {
		t.Fatalf("wc2/A/B/pi after r2 up = (%q, %v), want %q", gotPi, err, "Pi updated in r2.\n")
	}

	// Reproduce switch_tests.py #6: reverse update of switched dir + switched file back to r1 over HTTPv1.
	runSVN("up", "-r", "1", filepath.Join(wc2, "A", "B"), filepath.Join(wc2, "iota"))
	gotIota, err = wc2Root.ReadFile("iota")
	if err != nil || string(gotIota) != "This is the file 'gamma'.\n" {
		t.Fatalf("wc2/iota after -r1 up = (%q, %v), want %q", gotIota, err, "This is the file 'gamma'.\n")
	}
}
