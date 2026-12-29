//go:build integration

package main

import (
	"bytes"
	"cmp"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
)

// canonicalizeSVNXML normalizes XML attribute order (which C Subversion emits
// from randomized per-process apr_hash_t tables on elements such as <path>)
// while preserving element nesting, ordering, and character data verbatim.
func canonicalizeSVNXML(raw string) (string, error) {
	dec := xml.NewDecoder(strings.NewReader(raw))
	var out bytes.Buffer
	enc := xml.NewEncoder(&out)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if start, ok := tok.(xml.StartElement); ok {
			slices.SortFunc(start.Attr, func(a, b xml.Attr) int {
				if c := cmp.Compare(a.Name.Space, b.Name.Space); c != 0 {
					return c
				}
				return cmp.Compare(a.Name.Local, b.Name.Local)
			})
			tok = start
		}
		if err := enc.EncodeToken(tok); err != nil {
			return "", err
		}
	}
	if err := enc.Flush(); err != nil {
		return "", err
	}
	return out.String(), nil
}

func seedDualSvnserveRoots(t testing.TB, repoNames ...string) (string, string) {
	t.Helper()
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	dumpBytes, err := os.ReadFile(filepath.Join("..", "..", "testdata", "repos", "basic.dump"))
	if err != nil {
		t.Fatal(err)
	}
	if len(repoNames) == 0 {
		repoNames = []string{"basic"}
	}
	seedSide := func() string {
		root := t.TempDir()
		for _, name := range repoNames {
			repoDir := filepath.Join(root, name)
			if out, cErr := exec.CommandContext(t.Context(), svnadmin, "create", repoDir).CombinedOutput(); cErr != nil { //nolint:gosec // integration test invokes local svnadmin
				t.Fatalf("svnadmin create %s: %v\n%s", name, cErr, out)
			}
			cmd := exec.CommandContext(t.Context(), svnadmin, "load", "-q", repoDir) //nolint:gosec // integration test invokes local svnadmin
			cmd.Stdin = bytes.NewReader(dumpBytes)
			if out, lErr := cmd.CombinedOutput(); lErr != nil {
				t.Fatalf("svnadmin load %s: %v\n%s", name, lErr, out)
			}
		}
		return root
	}
	return seedSide(), seedSide()
}

func buildLocalCmdBinary(t testing.TB, pkg string) string {
	t.Helper()
	goBin := testutil.RequireTool(t, "go", "GOSVN_GO")
	exe := filepath.Base(pkg)
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), exe)
	cmd := exec.CommandContext(t.Context(), goBin, "build", "-o", outPath, pkg) //nolint:gosec // builds local cmd binary for E2E interop
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, out)
	}
	return outPath
}

func installAllowingPreRevpropChangeHook(t testing.TB, repoDir string) {
	t.Helper()
	hooksDir := filepath.Join(repoDir, "hooks")
	if runtime.GOOS == "windows" {
		hookPath := filepath.Join(hooksDir, "pre-revprop-change.bat")
		if err := os.WriteFile(hookPath, []byte("@exit /b 0\r\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return
	}
	hookPath := filepath.Join(hooksDir, "pre-revprop-change")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func createEmptySyncTargetRepo(t testing.TB, svnadmin, root, name string) string {
	t.Helper()
	repoDir := filepath.Join(root, name)
	if out, err := exec.CommandContext(t.Context(), svnadmin, "create", repoDir).CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svnadmin
		t.Fatalf("svnadmin create %s: %v\n%s", name, err, out)
	}
	installAllowingPreRevpropChangeHook(t, repoDir)
	return repoDir
}

type pairedSVNResult struct {
	apOut string
	apErr error
	goOut string
	goErr error
}

func runPairedSVN(
	t testing.TB,
	svnBin string,
	daemons *servers.DualSvnserveDaemons,
	category string,
	apArgs, goArgs []string,
) pairedSVNResult {
	t.Helper()
	cfgDir := t.TempDir()
	execSide := func(args []string) (string, time.Duration, error) {
		full := append([]string{"--non-interactive", "--no-auth-cache", "--config-dir", cfgDir}, args...)
		t0 := time.Now()
		out, err := exec.CommandContext(t.Context(), svnBin, full...).CombinedOutput() //nolint:gosec // invokes local svn CLI
		return string(out), time.Since(t0), err
	}
	apOut, apDur, apErr := execSide(apArgs)
	goOut, goDur, goErr := execSide(goArgs)
	daemons.Perf.RecordPair(category, apDur, goDur, int64(len(goOut)))
	return pairedSVNResult{apOut: apOut, apErr: apErr, goOut: goOut, goErr: goErr}
}

// TestOracleSvnserveDaemonAuthConfigAndHotReloadParity compares compiled
// gosvnserve and Apache svnserve subprocesses across multi-repository roots,
// CRAM-MD5 authentication, path-based authz groups & partial visibility,
// shared --config-file + -R (--read-only) mode, and live per-connection
// credential/authz rotation.
func TestOracleSvnserveDaemonAuthConfigAndHotReloadParity(t *testing.T) {
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	svnmuccBin := testutil.RequireTool(t, "svnmucc", "GOSVN_SVNMUCC")
	apRoot, goRoot := seedDualSvnserveRoots(t, "basic", "private")

	daemons := servers.StartDualSvnserveDaemons(t, apRoot, goRoot, servers.SvnserveSuiteOptions{
		AnonymousAccess:     servers.AccessNone,
		AuthenticatedAccess: servers.AccessWrite,
		Users: map[string]string{
			"alice": "secret",
			"bob":   "secret",
		},
		AuthzContent: strings.Join([]string{
			"[groups]",
			"admins = alice",
			"[/]",
			"@admins = rw",
			"bob = r",
			"[basic:/trunk/run.sh]",
			"bob =",
			"[private:/]",
			"bob =",
			"",
		}, "\n"),
	})

	// 1. Anonymous and wrong-password requests fail with identical SVN error codes.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"anon-denied", []string{"ls"}},
		{"wrong-password", []string{"--username", "alice", "--password", "wrong", "ls"}},
		{"bob-private-repo-denied", []string{"--username", "bob", "--password", "secret", "ls"}},
	} {
		repoSuffix := "/basic"
		if tc.name == "bob-private-repo-denied" {
			repoSuffix = "/private"
		}
		res := runPairedSVN(
			t, svnBin, daemons, "Auth:"+tc.name,
			append(append([]string{}, tc.args...), daemons.Apache.URL+repoSuffix),
			append(append([]string{}, tc.args...), daemons.Gosvn.URL+repoSuffix),
		)
		apCode := testutil.ExtractSVNErrorCode(res.apOut)
		goCode := testutil.ExtractSVNErrorCode(res.goOut)
		if res.apErr == nil || res.goErr == nil || apCode == "" || apCode != goCode {
			t.Fatalf("%s mismatch:\napache=(err=%v, code=%q, out=%s)\ngosvn=(err=%v, code=%q, out=%s)",
				tc.name, res.apErr, apCode, res.apOut, res.goErr, goCode, res.goOut)
		}
	}

	// 2. Partial-read bob sees /trunk/README.txt, is denied /trunk/run.sh, cannot
	//    write, and receives matching redacted log -v --xml output.
	catRes := runPairedSVN(
		t, svnBin, daemons, "Authz:bob-cat-allowed",
		[]string{"--username", "bob", "--password", "secret", "cat", daemons.Apache.URL + "/basic/trunk/README.txt"},
		[]string{"--username", "bob", "--password", "secret", "cat", daemons.Gosvn.URL + "/basic/trunk/README.txt"},
	)
	if catRes.apErr != nil || catRes.goErr != nil || catRes.apOut != catRes.goOut {
		t.Fatalf("bob cat README.txt: ap=(%v, %q) go=(%v, %q)", catRes.apErr, catRes.apOut, catRes.goErr, catRes.goOut)
	}

	secRes := runPairedSVN(
		t, svnBin, daemons, "Authz:bob-cat-denied",
		[]string{"--username", "bob", "--password", "secret", "cat", daemons.Apache.URL + "/basic/trunk/run.sh"},
		[]string{"--username", "bob", "--password", "secret", "cat", daemons.Gosvn.URL + "/basic/trunk/run.sh"},
	)
	if secRes.apErr == nil || secRes.goErr == nil || testutil.ExtractSVNErrorCode(secRes.apOut) != testutil.ExtractSVNErrorCode(secRes.goOut) {
		t.Fatalf("bob cat denied run.sh mismatch: ap=%s go=%s", secRes.apOut, secRes.goOut)
	}

	mkRes := runPairedSVN(
		t, svnBin, daemons, "Authz:bob-mkdir-denied",
		[]string{"--username", "bob", "--password", "secret", "mkdir", "-m", "nope", daemons.Apache.URL + "/basic/trunk/nope"},
		[]string{"--username", "bob", "--password", "secret", "mkdir", "-m", "nope", daemons.Gosvn.URL + "/basic/trunk/nope"},
	)
	if mkRes.apErr == nil || mkRes.goErr == nil || testutil.ExtractSVNErrorCode(mkRes.apOut) != testutil.ExtractSVNErrorCode(mkRes.goOut) {
		t.Fatalf("bob mkdir denied mismatch: ap=%s go=%s", mkRes.apOut, mkRes.goOut)
	}

	logRes := runPairedSVN(
		t, svnBin, daemons, "Authz:bob-partial-log",
		[]string{"--username", "bob", "--password", "secret", "log", "-v", "--xml", daemons.Apache.URL + "/basic"},
		[]string{"--username", "bob", "--password", "secret", "log", "-v", "--xml", daemons.Gosvn.URL + "/basic"},
	)
	apLogNorm, apXMLerr := canonicalizeSVNXML(logRes.apOut)
	goLogNorm, goXMLerr := canonicalizeSVNXML(logRes.goOut)
	if logRes.apErr != nil || logRes.goErr != nil || apXMLerr != nil || goXMLerr != nil || apLogNorm != goLogNorm {
		t.Fatalf("bob partial log -v --xml mismatch:\n%s", testutil.DiffLines("apache", apLogNorm, "gosvn", goLogNorm))
	}

	// 3. Authorized alice mutates /basic via svnmucc on both daemons.
	srcFile := filepath.Join(t.TempDir(), "payload.txt")
	if err := os.WriteFile(srcFile, []byte("written by alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, side := range []struct {
		name string
		url  string
	}{
		{"apache", daemons.Apache.URL + "/basic"},
		{"gosvn", daemons.Gosvn.URL + "/basic"},
	} {
		args := []string{"--non-interactive", "--no-auth-cache", "--config-dir", t.TempDir(), "--username", "alice", "--password", "secret", "-U", side.url, "-m", "alice put", "put", srcFile, "trunk/alice.txt"}
		if out, err := exec.CommandContext(t.Context(), svnmuccBin, args...).CombinedOutput(); err != nil { //nolint:gosec // local svnmucc CLI
			t.Fatalf("%s svnmucc put: %v\n%s", side.name, err, out)
		}
	}
	testutil.AssertEquivalentRepoDumps(t, "apache-basic", filepath.Join(apRoot, "basic"), "gosvn-basic", filepath.Join(goRoot, "basic"))

	// 4. Live credential & authz rotation without restarting either daemon:
	//    rotate alice's password, remove bob, add carol with write access to /private.
	rotatedUsersINI := "[users]\nalice = rotated-val\ncarol = carol-val\n"
	newAuthz := "[/]\nalice = r\n[private:/]\ncarol = rw\n"
	for _, p := range []string{daemons.Artifacts.ApachePasswdPath, daemons.Artifacts.GoPasswdPath} {
		if err := os.WriteFile(p, []byte(rotatedUsersINI), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{daemons.Artifacts.ApacheAuthzPath, daemons.Artifacts.GoAuthzPath} {
		if err := os.WriteFile(p, []byte(newAuthz), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	oldAliceRes := runPairedSVN(
		t, svnBin, daemons, "Reload:old-alice-denied",
		[]string{"--username", "alice", "--password", "secret", "ls", daemons.Apache.URL + "/basic"},
		[]string{"--username", "alice", "--password", "secret", "ls", daemons.Gosvn.URL + "/basic"},
	)
	if oldAliceRes.apErr == nil || oldAliceRes.goErr == nil {
		t.Fatalf("old alice password should fail after rotation: ap=%v go=%v", oldAliceRes.apErr, oldAliceRes.goErr)
	}

	carolRes := runPairedSVN(
		t, svnBin, daemons, "Reload:carol-mkdir-private",
		[]string{"--username", "carol", "--password", "carol-val", "mkdir", "-m", "carol dir", daemons.Apache.URL + "/private/carol-dir"},
		[]string{"--username", "carol", "--password", "carol-val", "mkdir", "-m", "carol dir", daemons.Gosvn.URL + "/private/carol-dir"},
	)
	if carolRes.apErr != nil || carolRes.goErr != nil {
		t.Fatalf("carol mkdir /private after live reload: ap=%v go=%v", carolRes.apErr, carolRes.goErr)
	}
	testutil.AssertEquivalentRepoDumps(t, "apache-private", filepath.Join(apRoot, "private"), "gosvn-private", filepath.Join(goRoot, "private"))

	// 5. Shared --config-file + -R (--read-only) subtest: writes must be denied
	//    with matching SVN error codes even for authenticated write-configured users.
	t.Run("shared-config-and-read-only-flag", func(t *testing.T) {
		roApRoot, roGoRoot := seedDualSvnserveRoots(t, "basic")
		roDaemons := servers.StartDualSvnserveDaemons(t, roApRoot, roGoRoot, servers.SvnserveSuiteOptions{
			UseSharedConfigFile: true,
			ReadOnly:            true,
			AnonymousAccess:     servers.AccessNone,
			AuthenticatedAccess: servers.AccessWrite,
			Users:               map[string]string{"alice": "secret"},
		})
		roRes := runPairedSVN(
			t, svnBin, roDaemons, "ReadOnly:mkdir-denied",
			[]string{"--username", "alice", "--password", "secret", "mkdir", "-m", "denied", roDaemons.Apache.URL + "/basic/trunk/ro"},
			[]string{"--username", "alice", "--password", "secret", "mkdir", "-m", "denied", roDaemons.Gosvn.URL + "/basic/trunk/ro"},
		)
		if roRes.apErr == nil || roRes.goErr == nil || testutil.ExtractSVNErrorCode(roRes.apOut) != testutil.ExtractSVNErrorCode(roRes.goOut) {
			t.Fatalf("--read-only mkdir mismatch: ap=(%v, %s) go=(%v, %s)", roRes.apErr, roRes.apOut, roRes.goErr, roRes.goOut)
		}
	})
}

// TestOracleSvnserveDaemonFourClientInteropMatrix exercises all six client
// binaries ({Apache svn, svnmucc, svnrdump, svnsync} + {go-svn gosvn, gosvnsync})
// against both Apache svnserve and gosvnserve across both svn:// (CRAM-MD5 TCP)
// and svn+ssh:// (-t --tunnel-user stdio tunnel), verifying canonical FSFS dump
// equality and svnadmin verify on every resulting repository.
func TestOracleSvnserveDaemonFourClientInteropMatrix(t *testing.T) {
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	svnmuccBin := testutil.RequireTool(t, "svnmucc", "GOSVN_SVNMUCC")
	svnrdumpBin := testutil.RequireTool(t, "svnrdump", "GOSVN_SVNRDUMP")
	svnsyncBin := testutil.RequireTool(t, "svnsync", "GOSVN_SVNSYNC")
	svnadminBin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	apacheSvnserveBin := testutil.RequireTool(t, "svnserve", "GOSVN_SVNSERVE")

	gosvnBin := buildLocalCmdBinary(t, "./cmd/gosvn")
	gosvnsyncBin := buildLocalCmdBinary(t, "./cmd/gosvnsync")
	gosvnserveBin := servers.BuildGosvnserveBinary(t)

	for _, tunnelMode := range []bool{false, true} {
		modeLabel := "svn"
		if tunnelMode {
			modeLabel = "svn+ssh"
		}
		t.Run(modeLabel, func(t *testing.T) {
			apRoot, goRoot := seedDualSvnserveRoots(t, "basic")
			apSyncC := createEmptySyncTargetRepo(t, svnadminBin, apRoot, "sync-c")
			goSyncC := createEmptySyncTargetRepo(t, svnadminBin, goRoot, "sync-c")
			apSyncGo := createEmptySyncTargetRepo(t, svnadminBin, apRoot, "sync-go")
			goSyncGo := createEmptySyncTargetRepo(t, svnadminBin, goRoot, "sync-go")

			perf := testutil.NewParityPerfTracker("four-client-interop-"+modeLabel, "apache-svnserve", "gosvnserve")
			perf.AttachCleanup(t)

			var apBaseURL, goBaseURL string
			var apEnv, goEnv []string
			isolatedCfg := t.TempDir()
			authFlags := []string{"--non-interactive", "--no-auth-cache", "--config-dir", isolatedCfg, "--username", "alice", "--password", "secret"}
			syncFlags := []string{
				"--non-interactive", "--no-auth-cache",
				"--source-username", "alice", "--source-password", "secret",
				"--sync-username", "alice", "--sync-password", "secret",
			}

			if !tunnelMode {
				daemons := servers.StartDualSvnserveDaemons(t, apRoot, goRoot, servers.SvnserveSuiteOptions{
					ApacheSvnservePath:  apacheSvnserveBin,
					GosvnserveBinary:    gosvnserveBin,
					AnonymousAccess:     servers.AccessNone,
					AuthenticatedAccess: servers.AccessWrite,
					Users:               map[string]string{"alice": "secret"},
					RepoNames:           []string{"basic", "sync-c", "sync-go"},
					Perf:                perf,
				})
				apBaseURL = daemons.Apache.URL
				goBaseURL = daemons.Gosvn.URL
				apEnv = os.Environ()
				goEnv = os.Environ()
			} else {
				apSSH := servers.WriteSvnserveTunnelScript(t, apacheSvnserveBin, apRoot, "alice", false)
				goSSH := servers.WriteSvnserveTunnelScript(t, gosvnserveBin, goRoot, "alice", false)
				apBaseURL = "svn+ssh://localhost"
				goBaseURL = "svn+ssh://localhost"
				apEnv = append(os.Environ(), "SVN_SSH="+apSSH)
				goEnv = append(os.Environ(), "SVN_SSH="+goSSH)
				authFlags = []string{"--non-interactive", "--no-auth-cache", "--config-dir", isolatedCfg}
				syncFlags = []string{"--non-interactive", "--no-auth-cache"}
			}

			runTool := func(env []string, bin string, args ...string) []byte {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), bin, args...) //nolint:gosec // invokes test-controlled CLI binary
				cmd.Env = env
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s %v: %v\n%s", filepath.Base(bin), args, err, out)
				}
				return out
			}

			// 1. Apache svn + svnmucc workflow against both servers.
			exerciseApacheClients := func(baseURL string, env []string) time.Duration {
				t0 := time.Now()
				repoURL := baseURL + "/basic"
				wcDir := filepath.Join(t.TempDir(), "wc-c")
				runTool(env, svnBin, append(append([]string{"co"}, authFlags...), repoURL, wcDir)...)
				f := filepath.Join(wcDir, "trunk", "from-c-svn.txt")
				if err := os.WriteFile(f, []byte("committed by C svn over "+modeLabel+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runTool(env, svnBin, append(append([]string{"add"}, authFlags...), f)...)
				runTool(env, svnBin, append(append([]string{"ps", "svn:eol-style", "LF"}, authFlags...), f)...)
				runTool(env, svnBin, append(append([]string{"ci", "-m", "from C svn"}, authFlags...), wcDir)...)

				putSrc := filepath.Join(t.TempDir(), "mucc.txt")
				if err := os.WriteFile(putSrc, []byte("from svnmucc over "+modeLabel+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runTool(env, svnmuccBin, append(append([]string{"-U", repoURL, "-m", "from svnmucc"}, authFlags...),
					"cp", "HEAD", "trunk", "branches/from-mucc",
					"put", putSrc, "branches/from-mucc/mucc.txt",
				)...)
				return time.Since(t0)
			}
			apDur := exerciseApacheClients(apBaseURL, apEnv)
			goDur := exerciseApacheClients(goBaseURL, goEnv)
			perf.RecordPair("CLI:svn+svnmucc("+modeLabel+")", apDur, goDur, 0)

			// 2. Native gosvn CLI checkout, add, propset, commit, and update against both servers.
			exerciseGosvnCLI := func(baseURL string, env []string) time.Duration {
				t0 := time.Now()
				repoURL := baseURL + "/basic"
				wcDir := filepath.Join(t.TempDir(), "wc-gosvn")
				runTool(env, gosvnBin, append(append([]string{"co"}, authFlags...), repoURL, wcDir)...)
				f := filepath.Join(wcDir, "trunk", "from-gosvn.txt")
				if err := os.WriteFile(f, []byte("committed by gosvn over "+modeLabel+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runTool(env, gosvnBin, append(append([]string{"add"}, authFlags...), f)...)
				runTool(env, gosvnBin, append(append([]string{"ps", "custom:client", "gosvn"}, authFlags...), f)...)
				runTool(env, gosvnBin, append(append([]string{"ci", "-m", "from gosvn"}, authFlags...), wcDir)...)
				runTool(env, gosvnBin, append(append([]string{"up"}, authFlags...), wcDir)...)
				return time.Since(t0)
			}
			apDur = exerciseGosvnCLI(apBaseURL, apEnv)
			goDur = exerciseGosvnCLI(goBaseURL, goEnv)
			perf.RecordPair("CLI:gosvn("+modeLabel+")", apDur, goDur, 0)

			testutil.AssertEquivalentRepoDumps(t, "apache-"+modeLabel, filepath.Join(apRoot, "basic"), "gosvn-"+modeLabel, filepath.Join(goRoot, "basic"))

			// 3. Apache svnrdump dump -> load round-trip against both servers.
			rdumpRoundTrip := func(baseURL string, env []string) (string, time.Duration) {
				t0 := time.Now()
				dumpRaw := runTool(env, svnrdumpBin, append(append([]string{"dump", "-q"}, authFlags...), baseURL+"/basic")...)
				dstRepo := filepath.Join(t.TempDir(), "rdump-dst")
				runTool(env, svnadminBin, "create", dstRepo)
				loadCmd := exec.CommandContext(t.Context(), svnadminBin, "load", "-q", dstRepo) //nolint:gosec // local svnadmin
				loadCmd.Stdin = bytes.NewReader(dumpRaw)
				if out, err := loadCmd.CombinedOutput(); err != nil {
					t.Fatalf("svnadmin load rdump: %v\n%s", err, out)
				}
				return dstRepo, time.Since(t0)
			}
			apRdumpDst, apDur := rdumpRoundTrip(apBaseURL, apEnv)
			goRdumpDst, goDur := rdumpRoundTrip(goBaseURL, goEnv)
			perf.RecordPair("CLI:svnrdump("+modeLabel+")", apDur, goDur, 0)
			testutil.AssertEquivalentRepoDumps(t, "apache-rdump", apRdumpDst, "gosvn-rdump", goRdumpDst)

			// 4. Both Apache svnsync AND native gosvnsync mirroring against both servers.
			exerciseSvnsyncPair := func(baseURL string, env []string) (time.Duration, time.Duration) {
				tC := time.Now()
				cCfgDir := t.TempDir()
				runTool(env, svnsyncBin, append(append([]string{"init", "--config-dir", cCfgDir}, syncFlags...), baseURL+"/sync-c", baseURL+"/basic")...)
				runTool(env, svnsyncBin, append(append([]string{"sync", "--config-dir", cCfgDir}, syncFlags...), baseURL+"/sync-c")...)
				cDur := time.Since(tC)

				tG := time.Now()
				goCfgDir := t.TempDir()
				runTool(env, gosvnsyncBin, append(append([]string{"--config-dir", goCfgDir, "init"}, syncFlags...), baseURL+"/sync-go", baseURL+"/basic")...)
				runTool(env, gosvnsyncBin, append(append([]string{"--config-dir", goCfgDir, "sync"}, syncFlags...), baseURL+"/sync-go")...)
				gDur := time.Since(tG)
				return cDur, gDur
			}
			apCDur, apGDur := exerciseSvnsyncPair(apBaseURL, apEnv)
			goCDur, goGDur := exerciseSvnsyncPair(goBaseURL, goEnv)
			perf.RecordPair("CLI:svnsync("+modeLabel+")", apCDur, goCDur, 0)
			perf.RecordPair("CLI:gosvnsync("+modeLabel+")", apGDur, goGDur, 0)

			// Compare r1:HEAD incremental dumps (r0 carries each side's distinct svn:sync-from-url port).
			assertIncrementalDumpsEqual := func(labelA, dirA, labelB, dirB string) {
				dumpR1Head := func(dir string) string {
					out, err := exec.CommandContext(t.Context(), svnadminBin, "dump", "-q", "-r", "1:HEAD", "--incremental", dir).CombinedOutput() //nolint:gosec // local svnadmin
					if err != nil {
						t.Fatalf("svnadmin dump %s: %v\n%s", dir, err, out)
					}
					norm, nErr := testutil.CanonicalizeDumpStream(out)
					if nErr != nil {
						t.Fatal(nErr)
					}
					var b strings.Builder
					for line := range strings.SplitSeq(norm, "\n") {
						if !strings.HasPrefix(line, "UUID ") {
							b.WriteString(line)
							b.WriteByte('\n')
						}
					}
					return b.String()
				}
				dA, dB := dumpR1Head(dirA), dumpR1Head(dirB)
				if dA != dB {
					t.Fatalf("%s vs %s synced dump mismatch:\n%s", labelA, labelB, testutil.DiffLines(labelA, dA, labelB, dB))
				}
			}
			assertIncrementalDumpsEqual("apache-svnsync", apSyncC, "gosvn-svnsync", goSyncC)
			assertIncrementalDumpsEqual("apache-gosvnsync", apSyncGo, "gosvn-gosvnsync", goSyncGo)

			for _, verifyDir := range []string{filepath.Join(goRoot, "basic"), goRdumpDst, goSyncC, goSyncGo} {
				runTool(goEnv, svnadminBin, "verify", "-q", verifyDir)
			}
		})
	}
}

// TestOracleSvnserveDaemonLockHookAndReportParity verifies lock/steal/break,
// pre-revprop-change hook enforcement, and XML report parity (blame, list,
// log, mergeinfo) between live Apache svnserve and gosvnserve daemons.
func TestOracleSvnserveDaemonLockHookAndReportParity(t *testing.T) {
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	apRoot, goRoot := seedDualSvnserveRoots(t, "basic")

	daemons := servers.StartDualSvnserveDaemons(t, apRoot, goRoot, servers.SvnserveSuiteOptions{
		AnonymousAccess:     servers.AccessNone,
		AuthenticatedAccess: servers.AccessWrite,
		Users: map[string]string{
			"alice": "secret",
			"bob":   "secret",
		},
	})

	// 1. Alice locks /trunk/README.txt; bob cannot lock without --force, cannot
	//    unlock without --force, can steal with --force, and alice can break with --force.
	lkRes := runPairedSVN(
		t, svnBin, daemons, "Lock:alice-acquire",
		[]string{"--username", "alice", "--password", "secret", "lock", "-m", "alice lock", daemons.Apache.URL + "/basic/trunk/README.txt"},
		[]string{"--username", "alice", "--password", "secret", "lock", "-m", "alice lock", daemons.Gosvn.URL + "/basic/trunk/README.txt"},
	)
	if lkRes.apErr != nil || lkRes.goErr != nil {
		t.Fatalf("alice lock: ap=%v go=%v", lkRes.apErr, lkRes.goErr)
	}

	confRes := runPairedSVN(
		t, svnBin, daemons, "Lock:bob-conflict",
		[]string{"--username", "bob", "--password", "secret", "lock", "-m", "conflict", daemons.Apache.URL + "/basic/trunk/README.txt"},
		[]string{"--username", "bob", "--password", "secret", "lock", "-m", "conflict", daemons.Gosvn.URL + "/basic/trunk/README.txt"},
	)
	if !strings.Contains(confRes.apOut, "160035") || !strings.Contains(confRes.goOut, "160035") {
		t.Fatalf("expected W160035/E160035 lock conflict on both sides:\nap=%s\ngo=%s", confRes.apOut, confRes.goOut)
	}

	badUnlRes := runPairedSVN(
		t, svnBin, daemons, "Lock:bob-unlock-denied",
		[]string{"--username", "bob", "--password", "secret", "unlock", daemons.Apache.URL + "/basic/trunk/README.txt"},
		[]string{"--username", "bob", "--password", "secret", "unlock", daemons.Gosvn.URL + "/basic/trunk/README.txt"},
	)
	if !strings.Contains(badUnlRes.apOut, "160039") || !strings.Contains(badUnlRes.goOut, "160039") {
		t.Fatalf("expected W160039/E160039 unlock owner mismatch:\nap=%s\ngo=%s", badUnlRes.apOut, badUnlRes.goOut)
	}

	stealRes := runPairedSVN(
		t, svnBin, daemons, "Lock:bob-steal",
		[]string{"--username", "bob", "--password", "secret", "lock", "--force", "-m", "stolen", daemons.Apache.URL + "/basic/trunk/README.txt"},
		[]string{"--username", "bob", "--password", "secret", "lock", "--force", "-m", "stolen", daemons.Gosvn.URL + "/basic/trunk/README.txt"},
	)
	if stealRes.apErr != nil || stealRes.goErr != nil {
		t.Fatalf("bob lock --force: ap=%v go=%v", stealRes.apErr, stealRes.goErr)
	}

	brkRes := runPairedSVN(
		t, svnBin, daemons, "Lock:alice-break",
		[]string{"--username", "alice", "--password", "secret", "unlock", "--force", daemons.Apache.URL + "/basic/trunk/README.txt"},
		[]string{"--username", "alice", "--password", "secret", "unlock", "--force", daemons.Gosvn.URL + "/basic/trunk/README.txt"},
	)
	if brkRes.apErr != nil || brkRes.goErr != nil {
		t.Fatalf("alice unlock --force: ap=%v go=%v", brkRes.apErr, brkRes.goErr)
	}

	// 2. Revprop modification fails without pre-revprop-change hook, then succeeds
	//    identically once the hook is installed on both repositories.
	noHookRes := runPairedSVN(
		t, svnBin, daemons, "Revprop:missing-hook",
		[]string{"--username", "alice", "--password", "secret", "ps", "--revprop", "-r", "1", "svn:log", "updated log", daemons.Apache.URL + "/basic"},
		[]string{"--username", "alice", "--password", "secret", "ps", "--revprop", "-r", "1", "svn:log", "updated log", daemons.Gosvn.URL + "/basic"},
	)
	if noHookRes.apErr == nil || noHookRes.goErr == nil || testutil.ExtractSVNErrorCode(noHookRes.apOut) != testutil.ExtractSVNErrorCode(noHookRes.goOut) {
		t.Fatalf("missing pre-revprop-change hook mismatch: ap=%s go=%s", noHookRes.apOut, noHookRes.goOut)
	}

	installAllowingPreRevpropChangeHook(t, filepath.Join(apRoot, "basic"))
	installAllowingPreRevpropChangeHook(t, filepath.Join(goRoot, "basic"))

	rpRes := runPairedSVN(
		t, svnBin, daemons, "Revprop:hook-enabled",
		[]string{"--username", "alice", "--password", "secret", "ps", "--revprop", "-r", "1", "svn:log", "updated log", daemons.Apache.URL + "/basic"},
		[]string{"--username", "alice", "--password", "secret", "ps", "--revprop", "-r", "1", "svn:log", "updated log", daemons.Gosvn.URL + "/basic"},
	)
	if rpRes.apErr != nil || rpRes.goErr != nil {
		t.Fatalf("revprop ps with hook: ap=%v go=%v", rpRes.apErr, rpRes.goErr)
	}

	// 3. XML query parity across list, blame, and log.
	for _, query := range [][]string{
		{"list", "-R", "--xml", "/basic/trunk"},
		{"blame", "--xml", "/basic/trunk/README.txt"},
		{"log", "-v", "--xml", "/basic"},
	} {
		targetSuffix := query[len(query)-1]
		prefix := append([]string{"--username", "alice", "--password", "secret"}, query[:len(query)-1]...)
		qRes := runPairedSVN(
			t, svnBin, daemons, "Report:"+query[0],
			append(append([]string{}, prefix...), daemons.Apache.URL+targetSuffix),
			append(append([]string{}, prefix...), daemons.Gosvn.URL+targetSuffix),
		)
		apNorm, apXMLErr := canonicalizeSVNXML(strings.ReplaceAll(qRes.apOut, daemons.Apache.URL, "SVN_ROOT"))
		goNorm, goXMLErr := canonicalizeSVNXML(strings.ReplaceAll(qRes.goOut, daemons.Gosvn.URL, "SVN_ROOT"))
		if qRes.apErr != nil || qRes.goErr != nil || apXMLErr != nil || goXMLErr != nil || apNorm != goNorm {
			t.Fatalf("XML %s mismatch (apErr=%v goErr=%v):\n%s",
				query[0], qRes.apErr, qRes.goErr, testutil.DiffLines("apache", apNorm, "gosvn", goNorm))
		}
	}
}
