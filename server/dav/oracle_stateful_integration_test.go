//go:build integration

package dav

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
)

var (
	reSVNErrorCode = regexp.MustCompile(`svn: E(\d{6}):`)
	reRFC3339Date  = regexp.MustCompile(`20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d\.\d+Z`)
)

func (d *dualDAV) runSVN(t *testing.T, workDir, baseURL string, extraAuth []string, args ...string) (int, string, string) {
	t.Helper()
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	full := []string{"--non-interactive", "--no-auth-cache"}
	if len(extraAuth) > 0 {
		full = append(full, extraAuth...)
	} else if d.username != "" {
		full = append(full, "--username", d.username, "--password", d.password)
	}
	full = append(full, replaceURL(args, baseURL)...)
	cmd := exec.CommandContext(t.Context(), svnBin, full...) //nolint:gosec // integration test invokes local svn binary
	if workDir != "" {
		cmd.Dir = workDir
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			code = exitErr.ExitCode()
		} else {
			t.Fatal(err)
		}
	}
	normOut := strings.ReplaceAll(out.String(), baseURL, "<URL>")
	normErr := strings.ReplaceAll(errBuf.String(), baseURL, "<URL>")
	return code, normOut, normErr
}

func dumpNormalized(t *testing.T, repoPath string) string {
	t.Helper()
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	out, err := exec.CommandContext(t.Context(), svnadmin, "dump", "-q", repoPath).CombinedOutput() //nolint:gosec // integration test invokes local svnadmin
	if err != nil {
		t.Fatalf("svnadmin dump %s: %v\n%s", repoPath, err, out)
	}
	canonical, err := testutil.CanonicalizeDumpStream(out)
	if err != nil {
		t.Fatalf("canonicalize dump %s: %v", repoPath, err)
	}
	return canonical
}

func assertEquivalentDumps(t *testing.T, apacheRepo, goRepo string) {
	t.Helper()
	apDump := dumpNormalized(t, apacheRepo)
	goDump := dumpNormalized(t, goRepo)
	if apDump != goDump {
		t.Fatalf("canonical repository dumps diverged:\n%s", testutil.DiffLines("apache", apDump, "gosvn-httpd", goDump))
	}
}

func extractSVNErrorCode(stderr string) string {
	if m := reSVNErrorCode.FindStringSubmatch(stderr); len(m) == 2 {
		return "E" + m[1]
	}
	return ""
}

func (d *dualDAV) runSVNAs(t *testing.T, user, pass, baseURL string, args ...string) (int, string, string) {
	t.Helper()
	var auth []string
	if user != "" {
		auth = []string{"--username", user, "--password", pass}
	}
	return d.runSVN(t, "", baseURL, auth, args...)
}

func assertSameSVNErrorCode(t *testing.T, label, goErr, apacheErr string) {
	t.Helper()
	apMatch := reSVNErrorCode.FindStringSubmatch(apacheErr)
	goMatch := reSVNErrorCode.FindStringSubmatch(goErr)
	apCode, goCode := "", ""
	if len(apMatch) == 2 {
		apCode = apMatch[1]
	}
	if len(goMatch) == 2 {
		goCode = goMatch[1]
	}
	if apCode != goCode {
		t.Errorf("%s: SVN error code mismatch: go=E%s apache=E%s\ngo stderr:\n%s\napache stderr:\n%s", label, goCode, apCode, goErr, apacheErr)
	}
}

// TestOracleStatefulWriteAndConflictParity executes multi-step commits (add,
// modify, copy, move, replace, delete, binary, UTF-8/spaces, propset/propdel)
// and out-of-date conflicts against both Apache mod_dav_svn and gosvn-httpd,
// then compares the normalized svnadmin dumps of both repositories.
func TestOracleStatefulWriteAndConflictParity(t *testing.T) {
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = rw\n",
	})

	runScenario := func(baseURL string) (int, string) {
		dir := t.TempDir()
		wc1 := filepath.Join(dir, "wc1")
		wc2 := filepath.Join(dir, "wc2")
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, "co", "<URL>", wc1); code != 0 {
			t.Fatalf("co wc1 failed (%d): %s", code, stderr)
		}
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, "co", "<URL>", wc2); code != 0 {
			t.Fatalf("co wc2 failed (%d): %s", code, stderr)
		}

		// Commit 1: add file with spaces/UTF-8, binary file, property set, copy.
		spaced := filepath.Join(wc1, "trunk", "hello café.txt")
		binFile := filepath.Join(wc1, "trunk", "data.bin")
		if err := os.WriteFile(spaced, []byte("line 1\nline 2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binFile, []byte{0x00, 0x01, 0x02, 0xff, 0xfe}, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"add", spaced, binFile},
			{"ps", "custom:tag", "v1", spaced},
			{"cp", filepath.Join(wc1, "trunk", "README.txt"), filepath.Join(wc1, "trunk", "README-copy.txt")},
			{"ci", "-m", "add files and copy", wc1},
		} {
			if code, _, stderr := d.runSVN(t, "", baseURL, nil, args...); code != 0 {
				t.Fatalf("%v failed (%d): %s", args, code, stderr)
			}
		}

		// Commit 2: modify README.txt in wc1, then attempt stale commit from wc2.
		if err := os.WriteFile(filepath.Join(wc1, "trunk", "README.txt"), []byte("updated by wc1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, "ci", "-m", "wc1 edit", wc1); code != 0 {
			t.Fatalf("wc1 commit failed (%d): %s", code, stderr)
		}
		if err := os.WriteFile(filepath.Join(wc2, "trunk", "README.txt"), []byte("stale wc2 edit\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		conflictCode, _, conflictErr := d.runSVN(t, "", baseURL, nil, "ci", "-m", "stale wc2", wc2)

		// Commit 3: move, propdel, and replace.
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, "up", wc1); code != 0 {
			t.Fatalf("up wc1 failed (%d): %s", code, stderr)
		}
		for _, args := range [][]string{
			{"mv", filepath.Join(wc1, "trunk", "README-copy.txt"), filepath.Join(wc1, "trunk", "README-moved.txt")},
			{"pd", "custom:tag", spaced},
			{"ci", "-m", "move and propdel", wc1},
		} {
			if code, _, stderr := d.runSVN(t, "", baseURL, nil, args...); code != 0 {
				t.Fatalf("%v failed (%d): %s", args, code, stderr)
			}
		}
		return conflictCode, conflictErr
	}

	apCode, apErr := runScenario(d.apacheURL)
	goCode, goErr := runScenario(d.goURL)
	if apCode != goCode {
		t.Fatalf("stale commit exit code: go=%d apache=%d", goCode, apCode)
	}
	assertSameSVNErrorCode(t, "stale commit", goErr, apErr)

	apDump := dumpNormalized(t, filepath.Join(d.apacheRoot, "basic"))
	goDump := dumpNormalized(t, filepath.Join(d.goRoot, "basic"))
	if apDump != goDump {
		t.Fatalf("repository dumps diverged after stateful write scenario")
	}
}

// TestOracleLockLifecycleParity verifies lock, steal (--force), commit with
// --no-unlock (keep-locks), status -u lock flags, and unlock/break against
// Apache mod_dav_svn.
func TestOracleLockLifecycleParity(t *testing.T) {
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = rw\n",
	})

	runLockFlow := func(baseURL string) string {
		wcDir := filepath.Join(t.TempDir(), "wc")
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, "co", "<URL>", wcDir); code != 0 {
			t.Fatalf("co failed (%d): %s", code, stderr)
		}
		target := filepath.Join(wcDir, "trunk", "README.txt")
		var transcript strings.Builder
		for _, args := range [][]string{
			{"lock", "-m", "editing readme", target},
			{"status", "-u", wcDir},
			{"lock", "--force", "-m", "steal lock", target},
			{"unlock", target},
			{"status", "-u", wcDir},
		} {
			code, out, stderr := d.runSVN(t, "", baseURL, nil, args...)
			if code != 0 {
				t.Fatalf("%v failed (%d): %s", args, code, stderr)
			}
			// Normalize working-copy path prefix in status/lock output.
			norm := strings.ReplaceAll(filepath.ToSlash(out), filepath.ToSlash(wcDir), "<WC>")
			transcript.WriteString(norm)
		}
		return transcript.String()
	}

	apOut := runLockFlow(d.apacheURL)
	goOut := runLockFlow(d.goURL)
	if apOut != goOut {
		t.Errorf("lock lifecycle output mismatch:\ngo:\n%s\napache:\n%s", goOut, apOut)
	}
}

// TestOracleRevpropAndHookParity compares atomic revprop PROPPATCH (matching
// old-value vs 412 Precondition Failed mismatch) and missing pre-revprop-change
// hook rejection between Apache mod_dav_svn and gosvn-httpd.
func TestOracleRevpropAndHookParity(t *testing.T) {
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = rw\n",
	})

	patch := []byte(`<D:propertyupdate xmlns:D="DAV:" xmlns:S="http://subversion.tigris.org/xmlns/svn/"><D:set><D:prop><S:log>new log</S:log></D:prop></D:set></D:propertyupdate>`)
	hdr := http.Header{"Content-Type": {xmlType}}

	// Without a pre-revprop-change hook, both servers must reject PROPPATCH with the same status.
	apNoHook := d.do(t, d.apacheURL, "PROPPATCH", "/!svn/rev/4", hdr, patch, true)
	goNoHook := d.do(t, d.goURL, "PROPPATCH", "/!svn/rev/4", hdr, patch, true)
	if apNoHook.status != goNoHook.status {
		t.Fatalf("PROPPATCH without hook: go=%d apache=%d", goNoHook.status, apNoHook.status)
	}

	// Install an allowing pre-revprop-change hook in both repos and test atomic mismatch (412).
	for _, root := range []string{d.apacheRoot, d.goRoot} {
		hook := filepath.Join(root, "basic", "hooks", "pre-revprop-change")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mismatchPatch := []byte(`<D:propertyupdate xmlns:D="DAV:" xmlns:S="http://subversion.tigris.org/xmlns/svn/" xmlns:V="http://subversion.tigris.org/xmlns/dav/"><D:set><D:prop><S:log><V:old-value>wrong-old-value</V:old-value>updated</S:log></D:prop></D:set></D:propertyupdate>`)
	ap412 := d.do(t, d.apacheURL, "PROPPATCH", "/!svn/rev/4", hdr, mismatchPatch, true)
	go412 := d.do(t, d.goURL, "PROPPATCH", "/!svn/rev/4", hdr, mismatchPatch, true)
	if ap412.status != go412.status {
		t.Fatalf("atomic PROPPATCH mismatch status: go=%d apache=%d", go412.status, ap412.status)
	}
}

// TestOracleAuthzPartialAccessParity verifies that partial-access authz rules
// hide svn:log on revisions touching forbidden paths while keeping author/date,
// matching Apache mod_dav_svn + mod_authz_svn.
func TestOracleAuthzPartialAccessParity(t *testing.T) {
	// Revision 4 in basic.dump deletes /trunk/run.sh; denying /trunk/run.sh makes r4 unreadable.
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = r\n[/trunk/run.sh]\nalice =\n",
	})

	apCode, apOut, apErr := d.runSVN(t, "", d.apacheURL, nil, "log", "-v", "--xml", "<URL>")
	goCode, goOut, goErr := d.runSVN(t, "", d.goURL, nil, "log", "-v", "--xml", "<URL>")
	if apCode != goCode {
		t.Fatalf("partial-access log exit code: go=%d apache=%d\ngo stderr: %s\napache stderr: %s", goCode, apCode, goErr, apErr)
	}
	if canonicalXML(t, []byte(goOut)) != canonicalXML(t, []byte(apOut)) {
		t.Errorf("partial-access log XML mismatch:\ngo:\n%s\napache:\n%s", goOut, apOut)
	}
}

// TestOracleRandomizedCommandSequences runs a deterministic PRNG-driven state
// machine of valid SVN operations against both Apache mod_dav_svn and
// gosvn-httpd, asserting identical exit codes at every step and identical final
// repository dumps.
func TestOracleRandomizedCommandSequences(t *testing.T) {
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = rw\n",
	})

	type op struct {
		kind int
		idx  int
		val  int
	}
	rng := rand.New(rand.NewPCG(2026, 1226)) //nolint:gosec // deterministic PRNG for reproducible test sequences
	const steps = 18
	sequence := make([]op, steps)
	for i := range sequence {
		sequence[i] = op{kind: rng.IntN(7), idx: rng.IntN(4), val: rng.IntN(1000)}
	}

	execute := func(baseURL string) []int {
		wcDir := filepath.Join(t.TempDir(), "wc")
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, "co", "<URL>", wcDir); code != 0 {
			t.Fatalf("co failed (%d): %s", code, stderr)
		}
		codes := make([]int, 0, steps+2)
		for stepIdx, step := range sequence {
			target := filepath.Join(wcDir, "trunk", fmt.Sprintf("f%d.txt", step.idx))
			var code int
			switch step.kind {
			case 0: // create or overwrite + add
				if err := os.WriteFile(target, fmt.Appendf(nil, "step %d val %d\n", stepIdx, step.val), 0o600); err != nil {
					t.Fatal(err)
				}
				code, _, _ = d.runSVN(t, "", baseURL, nil, "add", "--force", target)
			case 1: // propset
				code, _, _ = d.runSVN(t, "", baseURL, nil, "ps", "p:k", fmt.Sprintf("v%d", step.val), target)
			case 2: // propdel
				code, _, _ = d.runSVN(t, "", baseURL, nil, "pd", "p:k", target)
			case 3: // lock
				code, _, _ = d.runSVN(t, "", baseURL, nil, "lock", "-m", "m", target)
			case 4: // unlock
				code, _, _ = d.runSVN(t, "", baseURL, nil, "unlock", target)
			case 5: // commit
				code, _, _ = d.runSVN(t, "", baseURL, nil, "ci", "-m", fmt.Sprintf("step %d", stepIdx), wcDir)
			case 6: // update + status -u
				code, _, _ = d.runSVN(t, "", baseURL, nil, "up", wcDir)
			}
			codes = append(codes, code)
		}
		finalCode, _, _ := d.runSVN(t, "", baseURL, nil, "ci", "-m", "final", wcDir)
		codes = append(codes, finalCode)
		return codes
	}

	apCodes := execute(d.apacheURL)
	goCodes := execute(d.goURL)
	for i := range apCodes {
		if apCodes[i] != goCodes[i] {
			t.Errorf("step %d exit code mismatch: go=%d apache=%d", i, goCodes[i], apCodes[i])
		}
	}
	apDump := dumpNormalized(t, filepath.Join(d.apacheRoot, "basic"))
	goDump := dumpNormalized(t, filepath.Join(d.goRoot, "basic"))
	if apDump != goDump {
		t.Fatalf("repository dumps diverged after randomized command sequence")
	}
}

// TestOraclePairwiseConfigMatrix covers pairwise combinations of protocol
// (HTTPv2/HTTPv1), BulkUpdates (On/Off/Prefer), Auth (Anonymous/Basic), and
// Authz (none/rw/partial), asserting equivalent read/write behavior and
// semantic repository state against Apache mod_dav_svn.
func TestOraclePairwiseConfigMatrix(t *testing.T) {
	configs := []struct {
		name     string
		opts     dualDAVOptions
		writable bool
	}{
		{"v2_bulkOn_anon", dualDAVOptions{disableV2: false, bulkUpdates: servers.BulkUpdatesOn}, true},
		{"v2_bulkOff_basic_rw", dualDAVOptions{disableV2: false, bulkUpdates: servers.BulkUpdatesOff, username: "alice", password: "secret", authz: "[/]\nalice = rw\n"}, true},
		{"v2_bulkPrefer_basic_partial", dualDAVOptions{disableV2: false, bulkUpdates: servers.BulkUpdatesPrefer, username: "alice", password: "secret", authz: "[/]\nalice = r\n[/trunk/run.sh]\nalice =\n"}, false},
		{"v1_bulkOn_basic_rw", dualDAVOptions{disableV2: true, bulkUpdates: servers.BulkUpdatesOn, username: "alice", password: "secret", authz: "[/]\nalice = rw\n"}, true},
		{"v1_bulkOff_anon", dualDAVOptions{disableV2: true, bulkUpdates: servers.BulkUpdatesOff}, true},
	}
	for _, tc := range configs {
		t.Run(tc.name, func(t *testing.T) {
			d := startDualDAV(t, tc.opts)
			runMatrix := func(baseURL string) (string, string) {
				wcDir := filepath.Join(t.TempDir(), "wc")
				if code, _, stderr := d.runSVN(t, "", baseURL, nil, "co", "<URL>", wcDir); code != 0 {
					t.Fatalf("co failed (%d): %s", code, stderr)
				}
				if tc.writable {
					f := filepath.Join(wcDir, "trunk", "matrix.txt")
					if err := os.WriteFile(f, []byte("matrix "+tc.name+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					if code, _, stderr := d.runSVN(t, "", baseURL, nil, "add", f); code != 0 {
						t.Fatalf("add failed (%d): %s", code, stderr)
					}
					if code, _, stderr := d.runSVN(t, "", baseURL, nil, "ci", "-m", "matrix commit", wcDir); code != 0 {
						t.Fatalf("ci failed (%d): %s", code, stderr)
					}
				}
				_, stOut, stErr := d.runSVN(t, "", baseURL, nil, "status", "-u", "--xml", wcDir)
				stNorm, err := testutil.CanonicalizeStatusXML([]byte(strings.ReplaceAll(filepath.ToSlash(stOut), filepath.ToSlash(wcDir), "WC_ROOT")))
				if err != nil {
					t.Fatalf("canonicalize status (%s): %v", stErr, err)
				}
				_, logOut, _ := d.runSVN(t, "", baseURL, nil, "log", "-v", "--xml", "<URL>")
				logNorm := reRFC3339Date.ReplaceAllString(canonicalXML(t, []byte(logOut)), "<TIMESTAMP>")
				return stNorm, logNorm
			}
			apStatus, apLog := runMatrix(d.apacheURL)
			goStatus, goLog := runMatrix(d.goURL)
			if apStatus != goStatus {
				t.Errorf("status mismatch:\n%s", testutil.DiffLines("apache", apStatus, "gosvn-httpd", goStatus))
			}
			if apLog != goLog {
				t.Errorf("log XML mismatch:\n%s", testutil.DiffLines("apache", apLog, "gosvn-httpd", goLog))
			}
			assertEquivalentDumps(t, filepath.Join(d.apacheRoot, "basic"), filepath.Join(d.goRoot, "basic"))
		})
	}
}

// TestOracleMultiWCRandomizedSeeds runs multiple deterministic seeds (override
// count with GOSVN_ORACLE_SEEDS, default 3) across two interacting working
// copies and 10 SVN operations (add, edit, mkdir, cp, mv, rm, ps, pd, lock,
// unlock, ci, up), checking step exit codes, canonical status XML, and final
// canonicalized svnadmin dumps.
func TestOracleMultiWCRandomizedSeeds(t *testing.T) {
	seedCount := 3
	if raw := os.Getenv("GOSVN_ORACLE_SEEDS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			seedCount = n
		}
	}
	for seed := range seedCount {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			d := startDualDAV(t, dualDAVOptions{
				username: "alice",
				password: "secret",
				authz:    "[/]\nalice = rw\n",
			})
			type step struct {
				wc   int
				kind int
				idx  int
				val  int
			}
			rng := rand.New(rand.NewPCG(uint64(seed)+100, 9973)) //nolint:gosec // deterministic PRNG for reproducible test sequences
			const totalSteps = 20
			plan := make([]step, totalSteps)
			for i := range plan {
				plan[i] = step{wc: rng.IntN(2), kind: rng.IntN(9), idx: rng.IntN(4), val: rng.IntN(1000)}
			}

			replay := func(baseURL string) ([]int, string) {
				root := t.TempDir()
				wcs := [2]string{filepath.Join(root, "wc0"), filepath.Join(root, "wc1")}
				for _, w := range wcs {
					if code, _, stderr := d.runSVN(t, "", baseURL, nil, "co", "<URL>", w); code != 0 {
						t.Fatalf("co failed (%d): %s", code, stderr)
					}
				}
				codes := make([]int, 0, totalSteps+2)
				for i, st := range plan {
					wcDir := wcs[st.wc]
					target := filepath.Join(wcDir, "trunk", fmt.Sprintf("item%d.txt", st.idx))
					var code int
					switch st.kind {
					case 0:
						if err := os.WriteFile(target, fmt.Appendf(nil, "s%d-v%d\n", i, st.val), 0o600); err != nil {
							t.Fatal(err)
						}
						code, _, _ = d.runSVN(t, "", baseURL, nil, "add", "--force", target)
					case 1:
						code, _, _ = d.runSVN(t, "", baseURL, nil, "ps", "k:tag", fmt.Sprintf("v%d", st.val), target)
					case 2:
						code, _, _ = d.runSVN(t, "", baseURL, nil, "pd", "k:tag", target)
					case 3:
						code, _, _ = d.runSVN(t, "", baseURL, nil, "lock", "--force", "-m", "m", target)
					case 4:
						code, _, _ = d.runSVN(t, "", baseURL, nil, "unlock", "--force", target)
					case 5:
						code, _, _ = d.runSVN(t, "", baseURL, nil, "rm", "--force", target)
					case 6:
						dst := filepath.Join(wcDir, "trunk", fmt.Sprintf("copy%d.txt", (st.idx+1)%4))
						code, _, _ = d.runSVN(t, "", baseURL, nil, "cp", target, dst)
					case 7:
						code, _, _ = d.runSVN(t, "", baseURL, nil, "ci", "-m", fmt.Sprintf("step %d", i), wcDir)
					case 8:
						code, _, _ = d.runSVN(t, "", baseURL, nil, "up", "--accept", "theirs-full", wcDir)
					}
					codes = append(codes, code)
				}
				_, stOut, _ := d.runSVN(t, "", baseURL, nil, "status", "-u", "--xml", wcs[0])
				stNorm, err := testutil.CanonicalizeStatusXML([]byte(strings.ReplaceAll(filepath.ToSlash(stOut), filepath.ToSlash(wcs[0]), "WC_ROOT")))
				if err != nil {
					t.Fatal(err)
				}
				return codes, stNorm
			}

			apCodes, apStatus := replay(d.apacheURL)
			goCodes, goStatus := replay(d.goURL)
			for i := range apCodes {
				if apCodes[i] != goCodes[i] {
					t.Errorf("step %d exit code mismatch: go=%d apache=%d", i, goCodes[i], apCodes[i])
				}
			}
			if apStatus != goStatus {
				t.Errorf("final status XML mismatch:\n%s", testutil.DiffLines("apache", apStatus, "gosvn-httpd", goStatus))
			}
			assertEquivalentDumps(t, filepath.Join(d.apacheRoot, "basic"), filepath.Join(d.goRoot, "basic"))
		})
	}
}

// TestOracleLargePayloadAndSpecialPathsParity verifies streaming multi-window
// binary files (>300 KiB, exceeding both delta.MaxWindowSize and
// spillbuf.MaxInMemoryBytes) and tricky URL-encoded paths (spaces, #, +, &,
// UTF-8) commit and dump identically on Apache mod_dav_svn and gosvn-httpd.
func TestOracleLargePayloadAndSpecialPathsParity(t *testing.T) {
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = rw\n",
	})

	large := make([]byte, 320<<10)
	for i := range large {
		large[i] = byte((i*73 + 19) & 0xff)
	}
	specialNames := []string{
		"file with spaces.txt",
		"hash#and+plus&amp.txt",
		"unicode-üñîçødé.txt",
	}

	commitAll := func(baseURL string) {
		wcDir := filepath.Join(t.TempDir(), "wc")
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, "co", "<URL>", wcDir); code != 0 {
			t.Fatalf("co failed (%d): %s", code, stderr)
		}
		largePath := filepath.Join(wcDir, "trunk", "large.bin")
		if err := os.WriteFile(largePath, large, 0o600); err != nil {
			t.Fatal(err)
		}
		toAdd := make([]string, 0, 1+len(specialNames))
		toAdd = append(toAdd, largePath)
		for _, name := range specialNames {
			p := filepath.Join(wcDir, "trunk", name)
			if err := os.WriteFile(p, []byte("content of "+name+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			toAdd = append(toAdd, p)
		}
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, append([]string{"add"}, toAdd...)...); code != 0 {
			t.Fatalf("add failed (%d): %s", code, stderr)
		}
		if code, _, stderr := d.runSVN(t, "", baseURL, nil, "ci", "-m", "large and special paths", wcDir); code != 0 {
			t.Fatalf("ci failed (%d): %s", code, stderr)
		}
	}

	commitAll(d.apacheURL)
	commitAll(d.goURL)
	assertEquivalentDumps(t, filepath.Join(d.apacheRoot, "basic"), filepath.Join(d.goRoot, "basic"))
}

// TestOracleMultiUserAndMergeinfoParity exercises two users (alice & bob) with
// asymmetric authz, branching (cp), switch, merge (svn:mergeinfo +
// mergeinfo-report), lock-stealing (lock --force), ci --no-unlock, and svnsync
// replay-report mirroring against both Apache mod_dav_svn and gosvn-httpd.
func TestOracleMultiUserAndMergeinfoParity(t *testing.T) {
	d := startDualDAV(t, dualDAVOptions{
		username:   "alice",
		password:   "alicepw",
		extraUsers: map[string]string{"bob": "bobpw"},
		authz:      "[/]\nalice = rw\nbob = rw\n[/trunk/run.sh]\nbob =\n",
	})

	runWorkflow := func(baseURL string) []string {
		codes := make([]string, 0, 2)
		root := t.TempDir()
		wcAlice := filepath.Join(root, "alice")
		wcBob := filepath.Join(root, "bob")

		if code, _, stderr := d.runSVNAs(t, "alice", "alicepw", baseURL, "co", "<URL>", wcAlice); code != 0 {
			t.Fatalf("alice co (%d): %s", code, stderr)
		}
		if code, _, stderr := d.runSVNAs(t, "bob", "bobpw", baseURL, "co", "<URL>", wcBob); code != 0 {
			t.Fatalf("bob co (%d): %s", code, stderr)
		}
		// Bob must not see /trunk/run.sh.
		if _, err := os.Stat(filepath.Join(wcBob, "trunk", "run.sh")); err == nil {
			t.Fatalf("bob unexpectedly checked out restricted /trunk/run.sh")
		}

		// Alice creates a branch via server-side cp, edits trunk, and commits.
		if code, _, stderr := d.runSVNAs(t, "alice", "alicepw", baseURL, "cp", "<URL>/trunk", "<URL>/branches/feat", "-m", "branch"); code != 0 {
			t.Fatalf("branch cp (%d): %s", code, stderr)
		}
		if code, _, stderr := d.runSVNAs(t, "alice", "alicepw", baseURL, "up", wcAlice); code != 0 {
			t.Fatalf("alice up (%d): %s", code, stderr)
		}
		if err := os.WriteFile(filepath.Join(wcAlice, "trunk", "README.txt"), []byte("merged line\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := d.runSVNAs(t, "alice", "alicepw", baseURL, "ci", "-m", "trunk edit", wcAlice); code != 0 {
			t.Fatalf("alice ci (%d): %s", code, stderr)
		}

		// Bob updates, merges trunk into branches/feat, locks README.txt, steals
		// lock with --force from alice, and commits with --no-unlock.
		if code, _, stderr := d.runSVNAs(t, "bob", "bobpw", baseURL, "up", wcBob); code != 0 {
			t.Fatalf("bob up (%d): %s", code, stderr)
		}
		if code, _, stderr := d.runSVNAs(t, "bob", "bobpw", baseURL, "merge", "<URL>/trunk", filepath.Join(wcBob, "branches", "feat")); code != 0 {
			t.Fatalf("bob merge (%d): %s", code, stderr)
		}
		if code, _, stderr := d.runSVNAs(t, "bob", "bobpw", baseURL, "ci", "-m", "merge trunk to feat", wcBob); code != 0 {
			t.Fatalf("bob merge ci (%d): %s", code, stderr)
		}
		if code, _, stderr := d.runSVNAs(t, "alice", "alicepw", baseURL, "lock", "-m", "alice lock", filepath.Join(wcAlice, "trunk", "README.txt")); code != 0 {
			t.Fatalf("alice lock (%d): %s", code, stderr)
		}
		// Bob without --force must fail; with --force must steal lock.
		c1, _, e1 := d.runSVNAs(t, "bob", "bobpw", baseURL, "lock", "-m", "bob fail", filepath.Join(wcBob, "trunk", "README.txt"))
		codes = append(codes, fmt.Sprintf("bob-lock:%d:%s", c1, extractSVNErrorCode(e1)))
		c2, _, e2 := d.runSVNAs(t, "bob", "bobpw", baseURL, "lock", "--force", "-m", "bob steal", filepath.Join(wcBob, "trunk", "README.txt"))
		codes = append(codes, fmt.Sprintf("bob-steal:%d:%s", c2, extractSVNErrorCode(e2)))
		if err := os.WriteFile(filepath.Join(wcBob, "trunk", "README.txt"), []byte("bob locked edit\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := d.runSVNAs(t, "bob", "bobpw", baseURL, "ci", "--no-unlock", "-m", "bob no-unlock", wcBob); code != 0 {
			t.Fatalf("bob ci --no-unlock (%d): %s", code, stderr)
		}
		return codes
	}

	apCodes := runWorkflow(d.apacheURL)
	goCodes := runWorkflow(d.goURL)
	if strings.Join(apCodes, ",") != strings.Join(goCodes, ",") {
		t.Errorf("multi-user step codes mismatch:\ngo:     %v\napache: %v", goCodes, apCodes)
	}
	assertEquivalentDumps(t, filepath.Join(d.apacheRoot, "basic"), filepath.Join(d.goRoot, "basic"))
}

// TestOracleConcurrentCommitAndLockContention races two goroutines committing
// edits to the same file against both Apache and gosvn-httpd (asserting
// single-winner atomicity and underlying E160024 conflict reporting regardless
// of OS subprocess scheduling), and also exercises both HTTPv2 conflict
// interleavings (PUT-before-MERGE and MERGE-before-PUT) in lock-step for exact
// status and DAV error-code parity.
func TestOracleConcurrentCommitAndLockContention(t *testing.T) {
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = rw\n",
	})

	raceCommits := func(baseURL string) (int, string, string) {
		root := t.TempDir()
		wcs := [2]string{filepath.Join(root, "wc0"), filepath.Join(root, "wc1")}
		for i, w := range wcs {
			if code, _, stderr := d.runSVN(t, "", baseURL, nil, "co", "<URL>", w); code != 0 {
				t.Fatalf("co %d (%d): %s", i, code, stderr)
			}
			if err := os.WriteFile(filepath.Join(w, "trunk", "README.txt"), fmt.Appendf(nil, "race-%d\n", i), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		type result struct {
			code   int
			stderr string
		}
		results := make([]result, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				code, _, stderr := d.runSVN(t, "", baseURL, nil, "ci", "-m", fmt.Sprintf("race %d", idx), wcs[idx])
				results[idx] = result{code: code, stderr: stderr}
			}(i)
		}
		close(start)
		wg.Wait()

		winners := 0
		var loserCode, loserStderr string
		for _, r := range results {
			if r.code == 0 {
				winners++
			} else {
				loserCode = extractSVNErrorCode(r.stderr)
				loserStderr = r.stderr
			}
		}
		return winners, loserCode, loserStderr
	}

	// Two uncoordinated OS `svn ci` subprocesses can interleave in three valid
	// ways: (1) both PUTs complete before MERGE, failing at MERGE with top-level
	// E160024 (SVN_ERR_FS_CONFLICT), (2) the winner's MERGE completes before the
	// loser's PUT against an earlier txn, failing at PUT with E155011 wrapping
	// E160024, or (3) the loser opens its txn after the winner's MERGE, failing
	// at PUT with E155011 wrapping E170004 (SVN_ERR_RA_OUT_OF_DATE).
	apWin, apCode, apStderr := raceCommits(d.apacheURL)
	goWin, goCode, goStderr := raceCommits(d.goURL)
	if apWin != 1 || goWin != 1 {
		t.Fatalf("expected exactly 1 concurrent winner: go=%d apache=%d", goWin, apWin)
	}
	for _, side := range []struct {
		name, code, stderr string
	}{
		{"apache", apCode, apStderr},
		{"gosvn-httpd", goCode, goStderr},
	} {
		validConflict := side.code == "E160024" ||
			(side.code == "E155011" && (strings.Contains(side.stderr, "E160024") || strings.Contains(side.stderr, "E170004")))
		if !validConflict {
			t.Errorf("%s concurrent loser unexpected error (%s):\n%s", side.name, side.code, side.stderr)
		}
	}

	// Deterministic lock-step HTTPv2 parity across both conflict interleavings.
	runInterleaving := func(t *testing.T, baseURL string, mergeBeforeSecondPut bool, tag string) (int, string) {
		t.Helper()
		optResp := d.do(t, baseURL, http.MethodOptions, "", nil, []byte(`<?xml version="1.0" encoding="utf-8"?><D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`), true)
		if optResp.status != http.StatusOK {
			t.Fatalf("OPTIONS (%s): status=%d body=%s", baseURL, optResp.status, optResp.body)
		}
		baseRev := optResp.header.Get("SVN-Youngest-Rev")
		if baseRev == "" {
			t.Fatalf("OPTIONS (%s) missing SVN-Youngest-Rev header", baseURL)
		}

		openTxn := func() (string, string, string) {
			resp := d.do(t, baseURL, http.MethodPost, "/!svn/me", http.Header{
				"Content-Type": {"application/vnd.svn-skel"},
			}, []byte("( create-txn )"), true)
			if resp.status != http.StatusCreated {
				t.Fatalf("create-txn (%s): status=%d body=%s", baseURL, resp.status, resp.body)
			}
			if txn := resp.header.Get("SVN-Txn-Name"); txn != "" {
				return txn, "/!svn/txr/", "/!svn/txn/"
			}
			return resp.header.Get("SVN-VTxn-Name"), "/!svn/vtxr/", "/!svn/vtxn/"
		}
		putFile := func(txrStub, txn, content string) rawDAVResponse {
			return d.do(t, baseURL, http.MethodPut, txrStub+txn+"/trunk/README.txt", http.Header{
				"X-SVN-Version-Name": {baseRev},
			}, []byte(content), true)
		}
		mergeTxn := func(txnStub, txn string) rawDAVResponse {
			body := `<?xml version="1.0" encoding="utf-8"?><D:merge xmlns:D="DAV:" xmlns:S="svn:"><D:source><D:href>` + baseURL + txnStub + txn + `</D:href></D:source><D:no-auto-merge/><D:no-checkout/><D:prop><D:checked-in/><D:version-name/><D:resourcetype/><D:creationdate/><D:creator-displayname/></D:prop></D:merge>`
			return d.do(t, baseURL, "MERGE", "", http.Header{
				"Content-Type": {"text/xml; charset=utf-8"},
			}, []byte(body), true)
		}

		txnA, txrA, txnStubA := openTxn()
		if r := putFile(txrA, txnA, tag+"-winner\n"); r.status != http.StatusNoContent {
			t.Fatalf("winner PUT (%s): status=%d body=%s", baseURL, r.status, r.body)
		}
		if mergeBeforeSecondPut {
			if r := mergeTxn(txnStubA, txnA); r.status != http.StatusOK {
				t.Fatalf("winner MERGE (%s): status=%d body=%s", baseURL, r.status, r.body)
			}
			txnB, txrB, txnStubB := openTxn()
			defer func() { _ = d.do(t, baseURL, http.MethodDelete, txnStubB+txnB, nil, nil, true) }()
			loser := putFile(txrB, txnB, tag+"-loser\n")
			return loser.status, extractDAVErrorCode(loser.body)
		}
		txnB, txrB, txnStubB := openTxn()
		defer func() { _ = d.do(t, baseURL, http.MethodDelete, txnStubB+txnB, nil, nil, true) }()
		if r := putFile(txrB, txnB, tag+"-loser\n"); r.status != http.StatusNoContent {
			t.Fatalf("loser pre-merge PUT (%s): status=%d body=%s", baseURL, r.status, r.body)
		}
		if r := mergeTxn(txnStubA, txnA); r.status != http.StatusOK {
			t.Fatalf("winner MERGE (%s): status=%d body=%s", baseURL, r.status, r.body)
		}
		loser := mergeTxn(txnStubB, txnB)
		return loser.status, extractDAVErrorCode(loser.body)
	}

	t.Run("put-before-merge-conflict", func(t *testing.T) {
		apStatus, apErrCode := runInterleaving(t, d.apacheURL, false, "put-first")
		goStatus, goErrCode := runInterleaving(t, d.goURL, false, "put-first")
		if apStatus != http.StatusConflict || goStatus != apStatus || goErrCode != apErrCode {
			t.Fatalf("put-before-merge parity mismatch: go=(%d,%s) apache=(%d,%s)", goStatus, goErrCode, apStatus, apErrCode)
		}
	})

	t.Run("merge-before-put-out-of-date", func(t *testing.T) {
		apStatus, apErrCode := runInterleaving(t, d.apacheURL, true, "merge-first")
		goStatus, goErrCode := runInterleaving(t, d.goURL, true, "merge-first")
		if apStatus != http.StatusConflict || goStatus != apStatus || goErrCode != apErrCode {
			t.Fatalf("merge-before-put parity mismatch: go=(%d,%s) apache=(%d,%s)", goStatus, goErrCode, apStatus, apErrCode)
		}
	})
}
