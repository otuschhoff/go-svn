//go:build integration

package svnproto

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/svn"
)

func sendRawSVNProtoSpec(addr string, spec svnProtoFuzzSpec) (parsedCommandOutcome, time.Duration, error) {
	t0 := time.Now()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return parsedCommandOutcome{}, 0, fmt.Errorf("dial %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	dec := rasvn.NewReader(conn)

	// 1. Server greeting + client handshake + auth exchange + repos info.
	if _, err = dec.Decode(); err != nil {
		return parsedCommandOutcome{}, 0, fmt.Errorf("decode greeting: %w", err)
	}
	repoURL := "svn://" + addr + "/basic"
	clientResp := fmt.Sprintf("( 2 ( edit-pipeline svndiff1 absent-entries depth mergeinfo log-revprops ) %s 11:oracle-fuzz ( ) )\n",
		formatRASVNStr(repoURL))
	if _, err = conn.Write([]byte(clientResp)); err != nil {
		return parsedCommandOutcome{}, 0, err
	}

	earlyOut, doneEarly, err := negotiateWireSession(conn, dec, spec.AuthUser, spec.AuthKey)
	if err != nil || doneEarly {
		return earlyOut, time.Since(t0), err
	}

	// 2. Send the fuzzed command, handle the per-command auth-request envelope,
	//    collect streamed items (for log and get-locations), and decode the
	//    final command result tuple.
	if _, err = conn.Write([]byte(spec.CommandWire + "\n")); err != nil {
		return parsedCommandOutcome{}, 0, err
	}
	cmdAuthOut, cmdAuthDone, err := consumeCommandAuthEnvelope(conn, dec, spec.AuthUser, spec.AuthKey)
	if err != nil || cmdAuthDone {
		return cmdAuthOut, time.Since(t0), err
	}

	streamPrefix, earlyFail, failedStream, err := readOptionalCommandStream(dec, spec.CommandWire)
	if err != nil || failedStream {
		return earlyFail, time.Since(t0), err
	}

	cmdItem, err := dec.Decode()
	dur := time.Since(t0)
	if err != nil {
		return parsedCommandOutcome{}, dur, fmt.Errorf("decode command response: %w", err)
	}
	out, err := parseCommandOutcomeItem(cmdItem)
	if err == nil && out.Status == "success" && streamPrefix != "" {
		out.Canonical = streamPrefix + out.Canonical
	}
	return out, dur, err
}

func readOptionalCommandStream(dec *rasvn.Reader, commandWire string) (string, parsedCommandOutcome, bool, error) {
	isLog := strings.HasPrefix(commandWire, "( log ")
	isGetLocs := strings.HasPrefix(commandWire, "( get-locations ")
	isList := strings.HasPrefix(commandWire, "( list ")
	if !isLog && !isGetLocs && !isList {
		return "", parsedCommandOutcome{}, false, nil
	}
	var streamItems []rasvn.Item
	for {
		item, stepErr := dec.Decode()
		if stepErr != nil {
			return "", parsedCommandOutcome{}, false, fmt.Errorf("decode command stream: %w", stepErr)
		}
		if item.Kind == rasvn.WordKind && item.Word == "done" {
			break
		}
		if isFailureEnvelope(item) {
			out, pErr := parseCommandOutcomeItem(item)
			return "", out, true, pErr
		}
		streamItems = append(streamItems, canonicalizeRASVNItem(item))
	}
	if isGetLocs || isList {
		slices.SortFunc(streamItems, compareLocationTuples)
	}
	prefix := formatCanonicalItem(rasvn.Item{Kind: rasvn.ListKind, List: streamItems}) + "|"
	return prefix, parsedCommandOutcome{}, false, nil
}

func isFailureEnvelope(item rasvn.Item) bool {
	return item.Kind == rasvn.ListKind && len(item.List) > 0 && item.List[0].Kind == rasvn.WordKind && item.List[0].Word == "failure"
}

func compareLocationTuples(a, b rasvn.Item) int {
	if a.Kind == rasvn.ListKind && b.Kind == rasvn.ListKind && len(a.List) > 0 && len(b.List) > 0 &&
		a.List[0].Kind == rasvn.NumberKind && b.List[0].Kind == rasvn.NumberKind {
		if a.List[0].Number < b.List[0].Number {
			return -1
		}
		if a.List[0].Number > b.List[0].Number {
			return 1
		}
	}
	return strings.Compare(formatCanonicalItem(a), formatCanonicalItem(b))
}

func hasNonEmptyAuthMechs(authItem rasvn.Item) bool {
	return authItem.Kind == rasvn.ListKind && len(authItem.List) > 1 &&
		authItem.List[1].Kind == rasvn.ListKind && len(authItem.List[1].List) > 0 &&
		authItem.List[1].List[0].Kind == rasvn.ListKind && len(authItem.List[1].List[0].List) > 0
}

func consumeCommandAuthEnvelope(conn net.Conn, dec *rasvn.Reader, user, key string) (parsedCommandOutcome, bool, error) {
	authItem, err := dec.Decode()
	if err != nil {
		return parsedCommandOutcome{}, false, fmt.Errorf("decode command auth envelope: %w", err)
	}
	authOut, err := parseCommandOutcomeItem(authItem)
	if err != nil || authOut.Status == "failure" {
		return authOut, true, err
	}
	if !hasNonEmptyAuthMechs(authItem) {
		return parsedCommandOutcome{}, false, nil
	}
	if user == "" {
		return parsedCommandOutcome{Status: "auth-challenge"}, true, nil
	}
	if err = completeWireAuth(conn, dec, user, key); err != nil {
		return parsedCommandOutcome{}, false, err
	}
	stepRes, err := dec.Decode()
	if err != nil {
		return parsedCommandOutcome{}, false, fmt.Errorf("decode step-up auth result: %w", err)
	}
	stepOut, err := parseCommandOutcomeItem(stepRes)
	if err != nil || stepOut.Status == "failure" {
		return stepOut, true, err
	}
	return parsedCommandOutcome{}, false, nil
}

func negotiateWireSession(conn net.Conn, dec *rasvn.Reader, user, key string) (parsedCommandOutcome, bool, error) {
	authChallenge, err := dec.Decode()
	if err != nil {
		return parsedCommandOutcome{}, false, fmt.Errorf("decode auth challenge: %w", err)
	}
	authOutcome, err := parseCommandOutcomeItem(authChallenge)
	if err != nil || authOutcome.Status == "failure" {
		return authOutcome, true, err
	}

	if err = completeWireAuth(conn, dec, user, key); err != nil {
		return parsedCommandOutcome{}, false, err
	}
	authResult, err := dec.Decode()
	if err != nil {
		return parsedCommandOutcome{}, false, fmt.Errorf("decode auth result: %w", err)
	}
	authFinal, err := parseCommandOutcomeItem(authResult)
	if err != nil || authFinal.Status == "failure" {
		return authFinal, true, err
	}

	reposInfo, err := dec.Decode()
	if err != nil {
		return parsedCommandOutcome{}, false, fmt.Errorf("decode repos info: %w", err)
	}
	reposOutcome, err := parseCommandOutcomeItem(reposInfo)
	if err != nil || reposOutcome.Status == "failure" {
		return reposOutcome, true, err
	}
	return parsedCommandOutcome{}, false, nil
}

func completeWireAuth(conn net.Conn, dec *rasvn.Reader, user, key string) error {
	if user == "" {
		_, err := conn.Write([]byte("( ANONYMOUS ( 0: ) )\n"))
		return err
	}
	if _, err := conn.Write([]byte("( CRAM-MD5 ( ) )\n")); err != nil {
		return err
	}
	stepItem, err := dec.Decode()
	if err != nil {
		return fmt.Errorf("decode CRAM-MD5 step: %w", err)
	}
	if stepItem.Kind != rasvn.ListKind || len(stepItem.List) < 2 || stepItem.List[1].Kind != rasvn.ListKind || len(stepItem.List[1].List) == 0 {
		return fmt.Errorf("unexpected CRAM-MD5 step tuple: %+v", stepItem)
	}
	challenge := stepItem.List[1].List[0].String
	mac := hmac.New(md5.New, []byte(key))
	_, _ = mac.Write(challenge)
	reply := user + " " + hex.EncodeToString(mac.Sum(nil))
	_, err = fmt.Fprintf(conn, "%d:%s ", len(reply), reply)
	return err
}

// FuzzOracleSVNProtoWireDifferential replays grammar-guided ra_svn wire queries
// against persistent Apache svnserve and gosvnserve instances, asserting
// identical success/failure status, SVN error codes, and canonicalized tuples.
func FuzzOracleSVNProtoWireDifferential(f *testing.F) {
	svnadmin := testutil.RequireTool(f, "svnadmin", "GOSVN_SVNADMIN")
	conf := "[general]\nanon-access = read\nauth-access = write\npassword-db = passwd\nauthz-db = authz\nrealm = DiffFuzz\n"
	extra := map[string]string{ //nolint:gosec // test fixture credentials
		"passwd": "[users]\nalice = fixture\nbob = fixture\n",
		"authz":  "[/]\n* = r\nalice = rw\nbob = r\n[/trunk/run.sh]\n* =\nalice = rw\nbob =\n",
	}
	apRoot, _ := loadBasicSvnserveRepoForFuzz(f, svnadmin, conf, extra)
	goRoot, _ := loadBasicSvnserveRepoForFuzz(f, svnadmin, conf, extra)

	apSrv := servers.StartSvnserve(f, apRoot, servers.SvnserveOptions{
		Username:            "alice",
		Password:            "fixture",
		Realm:               "DiffFuzz",
		AnonymousAccess:     servers.AccessRead,
		AuthenticatedAccess: servers.AccessWrite,
	})
	// Re-apply authz-db to apRoot after StartSvnserve writes its default svnserve.conf.
	if err := os.WriteFile(filepath.Join(apRoot, "basic", "conf", "svnserve.conf"), []byte(conf), 0o600); err != nil {
		f.Fatal(err)
	}
	for name, content := range extra {
		if err := os.WriteFile(filepath.Join(apRoot, "basic", "conf", name), []byte(content), 0o600); err != nil {
			f.Fatal(err)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.Fatal(err)
	}
	goSrv := &Server{Locator: server.Locator{Root: goRoot}}
	go func() { _ = goSrv.Serve(ln) }()
	f.Cleanup(func() { _ = goSrv.Shutdown(context.Background()) })
	goAddr := ln.Addr().String()

	perf := testutil.NewParityPerfTracker("fuzz-oracle-svnproto-wire", "apache-svnserve", "gosvnserve")
	perf.AttachCleanup(f)

	for i := range 20 {
		f.Add([]byte{byte(i), byte(i * 5), byte(i * 9), byte(i % 5), byte(i % 10)})
	}
	// Regression seed: get-dir on root at r3 where basic.dump carries a
	// trailing-newline svn:date revprop ("2020-01-02T00:00:00.000000Z\n").
	f.Add([]byte{0, 3, 3, 2, 3})

	f.Fuzz(func(t *testing.T, seed []byte) {
		spec := decodeSVNProtoFuzzSpec(seed)
		apOut, apDur, apErr := sendRawSVNProtoSpec(apSrv.Address, spec)
		if apErr != nil {
			t.Fatalf("apache svnserve (%s): %v", spec.Category, apErr)
		}
		goOut, goDur, goErr := sendRawSVNProtoSpec(goAddr, spec)
		if goErr != nil {
			t.Fatalf("gosvnserve (%s): %v", spec.Category, goErr)
		}
		perf.RecordPair(spec.Category, apDur, goDur, 0)
		if err := compareCommandOutcomes(apOut, goOut); err != nil {
			t.Fatalf("%s (%q) divergence:\n%v", spec.Category, spec.CommandWire, err)
		}
	})
}

func loadBasicSvnserveRepoForFuzz(tb testing.TB, svnadmin, svnserveConf string, extraConf map[string]string) (string, string) {
	tb.Helper()
	root := tb.TempDir()
	repo := filepath.Join(root, "basic")
	dumpRaw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "repos", "basic.dump"))
	if err != nil {
		tb.Fatal(err)
	}
	createOut, err := exec.CommandContext(tb.Context(), svnadmin, "create", repo).CombinedOutput() //nolint:gosec // integration test invokes local svnadmin
	if err != nil {
		tb.Fatalf("svnadmin create: %v\n%s", err, createOut)
	}
	loadCmd := exec.CommandContext(tb.Context(), svnadmin, "load", "-q", repo) //nolint:gosec // integration test invokes local svnadmin
	loadCmd.Stdin = bytes.NewReader(dumpRaw)
	if out, loadErr := loadCmd.CombinedOutput(); loadErr != nil {
		tb.Fatalf("svnadmin load: %v\n%s", loadErr, out)
	}
	if err := os.WriteFile(filepath.Join(repo, "conf", "svnserve.conf"), []byte(svnserveConf), 0o600); err != nil {
		tb.Fatal(err)
	}
	for name, content := range extraConf {
		if err := os.WriteFile(filepath.Join(repo, "conf", name), []byte(content), 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	return root, repo
}

// TestOracleDifferentialSVNProtoMutationSeeds executes randomized multi-step
// stateful ra.Session commit, property, copy, lock, and unlock sequences
// against paired Apache svnserve and gosvnserve instances, asserting identical
// step outcomes and canonical repository dump equivalence.
func TestOracleDifferentialSVNProtoMutationSeeds(t *testing.T) {
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	seeds := 5
	if raw := strings.TrimSpace(os.Getenv("GOSVN_ORACLE_SEEDS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			seeds = parsed
		}
	}

	perf := testutil.NewParityPerfTracker("differential-svnproto-mutations", "apache-svnserve", "gosvnserve")
	perf.AttachCleanup(t)

	for seedIdx := range seeds {
		t.Run(fmt.Sprintf("seed-%d", seedIdx), func(t *testing.T) {
			conf := "[general]\nanon-access = none\nauth-access = write\npassword-db = passwd\nrealm = MutFuzz\n"
			extra := map[string]string{"passwd": "[users]\nalice = secret\n"} //nolint:gosec // test fixture credentials
			apRoot, apRepo := loadBasicSvnserveRepoForFuzz(t, svnadmin, conf, extra)
			goRoot, goRepo := loadBasicSvnserveRepoForFuzz(t, svnadmin, conf, extra)

			apSrv := servers.StartSvnserve(t, apRoot, servers.SvnserveOptions{
				Username:            "alice",
				Password:            "secret",
				Realm:               "MutFuzz",
				AnonymousAccess:     servers.AccessNone,
				AuthenticatedAccess: servers.AccessWrite,
			})
			if err := os.WriteFile(filepath.Join(apRepo, "conf", "svnserve.conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(apRepo, "conf", "passwd"), []byte(extra["passwd"]), 0o600); err != nil {
				t.Fatal(err)
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			goSrv := &Server{Locator: server.Locator{Root: goRoot}}
			go func() { _ = goSrv.Serve(ln) }()
			t.Cleanup(func() { _ = goSrv.Shutdown(context.Background()) })

			cb := &ra.Callbacks{Config: config.New()}
			cb.Auth.Prompt.Simple = func(context.Context, string, string, bool) (*auth.Credentials, error) {
				return &auth.Credentials{Username: "alice", Password: "secret"}, nil
			}
			ctx := t.Context()
			apSess, _, err := ra.Open(ctx, strings.TrimSuffix(apSrv.URL, "/")+"/basic", cb)
			if err != nil {
				t.Fatalf("open apache ra.Session: %v", err)
			}
			defer func() { _ = apSess.Close() }()
			goSess, _, err := ra.Open(ctx, "svn://"+ln.Addr().String()+"/basic", cb)
			if err != nil {
				t.Fatalf("open gosvnserve ra.Session: %v", err)
			}
			defer func() { _ = goSess.Close() }()

			rng := rand.New(rand.NewPCG(uint64(seedIdx+1)*0x517cc1b727220a95, 0x9e3779b97f4a7c15)) //nolint:gosec // deterministic conformance PRNG
			for step := range 6 {
				fileRel := fmt.Sprintf("trunk/fuzz-%d-%d.txt", seedIdx, step)
				payload := fmt.Appendf(nil, "seed=%d step=%d rand=%d\n", seedIdx, step, rng.Uint64())
				propVal := fmt.Sprintf("v-%d", rng.IntN(1000))

				applyCommit := func(s ra.Session) (time.Duration, error) {
					t0 := time.Now()
					ed, cErr := s.GetCommitEditor(ctx, svn.Props{"svn:log": fmt.Appendf(nil, "step %d", step)}, nil, false, nil)
					if cErr != nil {
						return time.Since(t0), cErr
					}
					rEd, cErr := ed.OpenRoot(ctx, svn.InvalidRevnum)
					if cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					dEd, cErr := rEd.OpenDirectory(ctx, "trunk", svn.InvalidRevnum)
					if cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					fEd, cErr := dEd.AddFile(ctx, fileRel, nil)
					if cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					if cErr = fEd.ChangeProp(ctx, "fuzz:prop", []byte(propVal)); cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					wh, cErr := fEd.ApplyTextDelta(ctx, nil)
					if cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					sum, cErr := delta.SendContents(payload, wh)
					if cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					if cErr = fEd.Close(ctx, &sum); cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					if cErr = dEd.Close(ctx); cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					if cErr = rEd.Close(ctx); cErr != nil {
						_ = ed.AbortEdit(ctx)
						return time.Since(t0), cErr
					}
					closeErr := ed.CloseEdit(ctx)
					return time.Since(t0), closeErr
				}

				apDur, apStepErr := applyCommit(apSess)
				goDur, goStepErr := applyCommit(goSess)
				perf.RecordPair("Mutate:AddFile+Prop", apDur, goDur, int64(len(payload)))
				if apStepErr != nil || goStepErr != nil {
					t.Fatalf("step %d valid commit failed: ap=%v go=%v", step, apStepErr, goStepErr)
				}

				// Exercise lock + unlock parity on the newly committed file on odd steps.
				if step%2 == 1 {
					exercisePairedLockUnlock(ctx, t, perf, apSess, goSess, fileRel)
				}
			}

			testutil.AssertEquivalentRepoDumps(t, fmt.Sprintf("apache-seed-%d", seedIdx), apRepo, fmt.Sprintf("gosvn-seed-%d", seedIdx), goRepo)
		})
	}
}

func exercisePairedLockUnlock(ctx context.Context, t *testing.T, perf *testutil.ParityPerfTracker, apSess, goSess ra.Session, fileRel string) {
	t.Helper()
	latest, err := goSess.LatestRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var apTok, goTok string
	tAp := time.Now()
	if err = apSess.Lock(ctx, map[string]svn.Revnum{fileRel: latest}, "fuzz lock", false, func(_ string, lk *svn.Lock, cbErr error) error {
		if lk != nil {
			apTok = lk.Token
		}
		return cbErr
	}); err != nil {
		t.Fatalf("apache lock: %v", err)
	}
	apLkDur := time.Since(tAp)

	tGo := time.Now()
	if err = goSess.Lock(ctx, map[string]svn.Revnum{fileRel: latest}, "fuzz lock", false, func(_ string, lk *svn.Lock, cbErr error) error {
		if lk != nil {
			goTok = lk.Token
		}
		return cbErr
	}); err != nil {
		t.Fatalf("gosvnserve lock: %v", err)
	}
	perf.RecordPair("Mutate:Lock", apLkDur, time.Since(tGo), 0)

	if uErr := apSess.Unlock(ctx, map[string]string{fileRel: apTok}, false, nil); uErr != nil {
		t.Fatalf("apache unlock: %v", uErr)
	}
	if uErr := goSess.Unlock(ctx, map[string]string{fileRel: goTok}, false, nil); uErr != nil {
		t.Fatalf("gosvnserve unlock: %v", uErr)
	}
}

// TestOracleSVNProtoDirentDatesDifferential verifies live wire-level parity
// between Apache svnserve and gosvnserve across get-dir (with and without
// committed fields), stat, and list when revisions carry trailing-newline,
// short-fractional, pre-0.14 legacy, leap-second (:60Z), or deleted svn:date
// revision properties.
func TestOracleSVNProtoDirentDatesDifferential(t *testing.T) {
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	conf := "[general]\nanon-access = read\nauth-access = write\npassword-db = passwd\nrealm = DirentDates\n"
	extra := map[string]string{ //nolint:gosec // test fixture credentials
		"passwd": "[users]\nalice = fixture\n",
	}
	apRoot, apRepo := loadBasicSvnserveRepoForFuzz(t, svnadmin, conf, extra)
	goRoot, goRepo := loadBasicSvnserveRepoForFuzz(t, svnadmin, conf, extra)

	seedDateRevs := func(repoPath string) {
		ctx := t.Context()
		r, err := repos.Open(ctx, repoPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		for _, tc := range []struct {
			name    string
			rawDate string
			delDate bool
		}{
			{"d-newline.txt", "2020-01-02T00:00:00.000000Z\n", false},
			{"d-nulsuffix.txt", "2020-01-03T12:34:56.789000Z\x00suffix", false},
			{"d-canon.txt", "2002-05-13T19:00:50.966679Z", false},
			{"d-legacy.txt", "Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 010800)", false},
			{"d-leap.txt", "2016-12-31T23:59:60.000000Z", false},
			{"d-nodate.txt", "", true},
		} {
			txn, tErr := r.BeginTxnForCommit(ctx, repos.CommitOptions{})
			if tErr != nil {
				t.Fatal(tErr)
			}
			root, tErr := txn.Root(ctx)
			if tErr != nil {
				t.Fatal(tErr)
			}
			if tErr = root.MakeFile(ctx, "/"+tc.name); tErr != nil {
				t.Fatal(tErr)
			}
			if tErr = root.ApplyText(ctx, "/"+tc.name, strings.NewReader("payload\n")); tErr != nil {
				t.Fatal(tErr)
			}
			info, tErr := r.CommitTxn(ctx, txn, repos.CommitOptions{})
			if tErr != nil {
				t.Fatal(tErr)
			}
			var val []byte
			if !tc.delDate {
				val = []byte(tc.rawDate)
			}
			if tErr = r.WithRevpropHooks(false, false).ChangeRevisionProp(ctx, info.Revision, "svn:date", val, nil, true); tErr != nil {
				t.Fatal(tErr)
			}
		}
	}
	seedDateRevs(apRepo)
	seedDateRevs(goRepo)

	apSrv := servers.StartSvnserve(t, apRoot, servers.SvnserveOptions{
		Username:            "alice",
		Password:            "fixture",
		Realm:               "DirentDates",
		AnonymousAccess:     servers.AccessRead,
		AuthenticatedAccess: servers.AccessWrite,
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	goSrv := &Server{Locator: server.Locator{Root: goRoot}}
	go func() { _ = goSrv.Serve(ln) }()
	t.Cleanup(func() { _ = goSrv.Shutdown(context.Background()) })
	goAddr := ln.Addr().String()

	queries := []string{
		"( get-dir ( 0: ( ) false true ( kind size has-props created-rev time last-author ) ) )\n",
		"( get-dir ( 0: ( ) false true ( time ) ) )\n",
		"( get-dir ( 0: ( ) false true ( ) ) )\n",
		"( list ( 0: ( ) immediates ( kind size has-props created-rev time last-author ) ) )\n",
		"( stat ( 13:d-newline.txt ( ) ) )\n",
		"( stat ( 15:d-nulsuffix.txt ( ) ) )\n",
		"( stat ( 11:d-canon.txt ( ) ) )\n",
		"( stat ( 12:d-legacy.txt ( ) ) )\n",
		"( stat ( 10:d-leap.txt ( ) ) )\n",
		"( stat ( 12:d-nodate.txt ( ) ) )\n",
	}
	for _, q := range queries {
		spec := svnProtoFuzzSpec{
			Category:    "DirentDates",
			CommandWire: q,
		}
		apOut, _, apErr := sendRawSVNProtoSpec(apSrv.Address, spec)
		if apErr != nil {
			t.Fatalf("apache (%q): %v", q, apErr)
		}
		goOut, _, goErr := sendRawSVNProtoSpec(goAddr, spec)
		if goErr != nil {
			t.Fatalf("gosvnserve (%q): %v", q, goErr)
		}
		if cErr := compareCommandOutcomes(apOut, goOut); cErr != nil {
			t.Fatalf("wire divergence for %q:\n%v", q, cErr)
		}
	}
}
