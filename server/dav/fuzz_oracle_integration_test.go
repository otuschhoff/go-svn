//go:build integration

package dav

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
)

type persistentFuzzOracle struct {
	apacheRoot string
	goRoot     string
	apacheBase string
	goBase     string
	user       string
	pass       string
	client     *http.Client
	perf       *fuzzPerfRecorder
	iterSeq    atomic.Uint64
}

func startPersistentFuzzOracle(tb testing.TB, label string, disableV2 bool) *persistentFuzzOracle {
	tb.Helper()
	apacheRoot := loadSingleBasicDump(tb)
	goRoot := loadSingleBasicDump(tb)

	const user = "alice"
	const pass = "secret"
	apache := servers.StartHTTPD(tb, apacheRoot, servers.HTTPDOptions{
		Auth:        servers.HTTPAuthBasic,
		Username:    user,
		Password:    pass,
		DisableV2:   disableV2,
		BulkUpdates: servers.BulkUpdatesPrefer,
	})
	tb.Cleanup(apache.Close)

	goHandler := &Handler{
		ParentPath: goRoot,
		MountPath:  "/svn",
		DisableV2:  disableV2,
		Access: &AccessPolicy{
			Verify: func(u, p string) bool { return u == user && p == pass },
		},
	}
	goSrv := httptest.NewServer(goHandler)
	perf := newFuzzPerfRecorder(label)
	tb.Cleanup(func() {
		goSrv.Close()
		if s := perf.summary(); s != "" {
			tb.Logf("%s", s)
		}
	})

	tr := &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     30 * time.Second,
	}
	tb.Cleanup(tr.CloseIdleConnections)

	apacheOrigin := strings.TrimSuffix(strings.TrimSuffix(apache.URL, "/"), "/svn")
	return &persistentFuzzOracle{
		apacheRoot: apacheRoot,
		goRoot:     goRoot,
		apacheBase: apacheOrigin,
		goBase:     goSrv.URL,
		user:       user,
		pass:       pass,
		client: &http.Client{
			Transport: tr,
			// Compare the initial wire response (matching the emitted curl
			// reproducer) rather than silently hiding 301 vs 200 divergences.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		perf: perf,
	}
}

func (o *persistentFuzzOracle) sendOne(tb testing.TB, baseURL string, spec fuzzWireSpec) rawFuzzResp {
	tb.Helper()
	req, err := http.NewRequestWithContext(tb.Context(), spec.Method, baseURL+spec.Path, bytes.NewReader(spec.Body))
	if err != nil {
		tb.Fatal(err)
	}
	for k, v := range spec.Headers {
		req.Header.Set(k, v)
	}
	if spec.SendAuth {
		req.SetBasicAuth(o.user, o.pass)
	}
	t0 := time.Now()
	resp, err := o.client.Do(req)
	if err != nil {
		tb.Fatalf("%s %s%s: %v", spec.Method, baseURL, spec.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	dur := time.Since(t0)
	if err != nil {
		tb.Fatal(err)
	}
	return rawFuzzResp{Status: resp.StatusCode, Header: resp.Header, Body: raw, Duration: dur}
}

func (o *persistentFuzzOracle) checkWireSpec(tb testing.TB, spec fuzzWireSpec) {
	tb.Helper()
	ap := o.sendOne(tb, o.apacheBase, spec)
	gs := o.sendOne(tb, o.goBase, spec)
	o.perf.recordPair(ap.Duration, gs.Duration)
	if err := compareDifferentialWireResponses(spec, ap, gs); err != nil {
		tb.Fatalf("differential wire mismatch on %s %s: %v\n\nReproducer:\n%s",
			spec.Method, spec.Path, err,
			renderCurlReproducer(o.apacheBase, o.goBase, spec, o.user, o.pass))
	}
}

func deterministicSeedBytes(s1, s2 uint64, length int) []byte {
	rng := rand.New(rand.NewPCG(s1, s2)) //nolint:gosec // deterministic PRNG for reproducible differential oracle seeds
	buf := make([]byte, length)
	for i := range buf {
		v := rng.Uint64() & 0xff
		buf[i] = uint8(v)
	}
	return buf
}

func seedDifferentialWireCorpora() [][]byte {
	seeds := make([][]byte, 0, 64)
	for i := range 64 {
		seeds = append(seeds, deterministicSeedBytes(uint64(i+1), 0x676f73766e, 16))
	}
	return seeds
}

// TestOracleDifferentialWireFuzzCorpus runs 64 grammar-guided differential
// WebDAV wire requests against a persistent Apache httpd + mod_dav_svn and
// gosvn-httpd pair on every PR integration run, recording p50/p95 latency and
// speedup telemetry.
func TestOracleDifferentialWireFuzzCorpus(t *testing.T) {
	for _, disableV2 := range []bool{false, true} {
		label := "wire-v2"
		if disableV2 {
			label = "wire-v1"
		}
		t.Run(label, func(t *testing.T) {
			oracle := startPersistentFuzzOracle(t, label, disableV2)
			for idx, seed := range seedDifferentialWireCorpora() {
				spec := decodeFuzzWireSpec(seed)
				ap := oracle.sendOne(t, oracle.apacheBase, spec)
				gs := oracle.sendOne(t, oracle.goBase, spec)
				oracle.perf.recordPair(ap.Duration, gs.Duration)
				if err := compareDifferentialWireResponses(spec, ap, gs); err != nil {
					t.Errorf("seed #%d differential wire mismatch on %s %s: %v\n\nReproducer:\n%s",
						idx, spec.Method, spec.Path, err,
						renderCurlReproducer(oracle.apacheBase, oracle.goBase, spec, oracle.user, oracle.pass))
				}
			}
		})
	}
}

// FuzzOracleDAVWireParity fuzzes read/control WebDAV wire requests against a
// single persistent Apache httpd + mod_dav_svn and gosvn-httpd server pair over
// keep-alive connections:
//
//	go test -tags integration -run '^$' -fuzz='^FuzzOracleDAVWireParity$' -fuzztime=30s ./server/dav
func FuzzOracleDAVWireParity(f *testing.F) {
	oracle := startPersistentFuzzOracle(f, "FuzzOracleDAVWireParity", false)
	for _, s := range seedDifferentialWireCorpora()[:16] {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, seed []byte) {
		spec := decodeFuzzWireSpec(seed)
		oracle.checkWireSpec(t, spec)
	})
}

func (o *persistentFuzzOracle) createIsolatedRepoPair(tb testing.TB) (string, string, string) {
	tb.Helper()
	svnadmin := testutil.RequireTool(tb, "svnadmin", "GOSVN_SVNADMIN")
	dumpBytes, err := os.ReadFile("../../testdata/repos/basic.dump")
	if err != nil {
		tb.Fatal(err)
	}
	name := "mut-" + strconv.FormatUint(o.iterSeq.Add(1), 10)
	initOne := func(parent string) string {
		dir := filepath.Join(parent, name)
		if out, cErr := exec.CommandContext(tb.Context(), svnadmin, "create", dir).CombinedOutput(); cErr != nil { //nolint:gosec // local svnadmin
			tb.Fatalf("svnadmin create: %v\n%s", cErr, out)
		}
		loadCmd := exec.CommandContext(tb.Context(), svnadmin, "load", "-q", dir) //nolint:gosec // local svnadmin
		loadCmd.Stdin = bytes.NewReader(dumpBytes)
		if out, lErr := loadCmd.CombinedOutput(); lErr != nil {
			tb.Fatalf("svnadmin load: %v\n%s", lErr, out)
		}
		if chErr := os.Chmod(dir, 0o777); chErr != nil {
			tb.Fatal(chErr)
		}
		return dir
	}
	return name, initOne(o.apacheRoot), initOne(o.goRoot)
}

func (o *persistentFuzzOracle) runHTTPv2MutationPlan(tb testing.TB, repoName string, plan []fuzzMutationStep) {
	tb.Helper()
	prefix := "/svn/" + repoName

	execSide := func(baseURL string) ([]int, time.Duration) {
		t0 := time.Now()
		send := func(method, path string, hdrs map[string]string, body []byte) (int, http.Header, []byte) {
			req, err := http.NewRequestWithContext(tb.Context(), method, baseURL+path, bytes.NewReader(body))
			if err != nil {
				tb.Fatal(err)
			}
			for k, v := range hdrs {
				req.Header.Set(k, v)
			}
			req.SetBasicAuth(o.user, o.pass)
			resp, err := o.client.Do(req)
			if err != nil {
				tb.Fatalf("%s %s%s: %v", method, baseURL, path, err)
			}
			defer func() { _ = resp.Body.Close() }()
			raw, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				tb.Fatalf("read %s %s%s body: %v", method, baseURL, path, readErr)
			}
			return resp.StatusCode, resp.Header, raw
		}

		st, hdr, _ := send(http.MethodPost, prefix+"/!svn/me",
			map[string]string{"Content-Type": svnSkelContentType},
			[]byte("( create-txn-with-props ( 7 svn:log 9 fuzz-plan ) )"))
		if st != http.StatusCreated {
			tb.Fatalf("POST %s/!svn/me status=%d, want 201", baseURL+prefix, st)
		}
		txn := hdr.Get(headerSVNTxnName)
		statuses := make([]int, 0, len(plan)+1)

		for _, step := range plan {
			escapedRel := (&http.Request{}).URL
			_ = escapedRel
			urlRel := strings.ReplaceAll(step.RelPath, " ", "%20")
			switch step.Op {
			case fuzzOpMkcol:
				code, _, _ := send("MKCOL", prefix+"/!svn/txr/"+txn+"/"+urlRel, nil, nil)
				statuses = append(statuses, code)
			case fuzzOpPut:
				code, _, _ := send(http.MethodPut, prefix+"/!svn/txr/"+txn+"/"+urlRel, nil, step.Payload)
				statuses = append(statuses, code)
			case fuzzOpProppatch:
				ns := "http://subversion.tigris.org/xmlns/custom/"
				local := step.PropName
				if pfx, rest, ok := strings.Cut(step.PropName, ":"); ok && pfx == "svn" {
					ns = "http://subversion.tigris.org/xmlns/svn/"
					local = rest
				}
				xmlBody := fmt.Sprintf(`<D:propertyupdate xmlns:D="DAV:" xmlns:P=%q><D:set><D:prop><P:%s>%s</P:%s></D:prop></D:set></D:propertyupdate>`,
					ns, local, string(step.Payload), local)
				code, _, _ := send("PROPPATCH", prefix+"/!svn/txr/"+txn+"/"+urlRel, map[string]string{"Content-Type": xmlType}, []byte(xmlBody))
				statuses = append(statuses, code)
			case fuzzOpCopy:
				code, _, _ := send("COPY", prefix+"/!svn/rvr/4/trunk/README.txt",
					map[string]string{"Destination": baseURL + prefix + "/!svn/txr/" + txn + "/" + urlRel, "Overwrite": "T"}, nil)
				statuses = append(statuses, code)
			case fuzzOpDelete:
				code, _, _ := send(http.MethodDelete, prefix+"/!svn/txr/"+txn+"/"+urlRel, nil, nil)
				statuses = append(statuses, code)
			case fuzzOpLockUnlock:
				lockXML := fmt.Sprintf(`<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner>%s</D:owner></D:lockinfo>`, string(step.Payload))
				lCode, lHdr, _ := send("LOCK", prefix+"/"+urlRel, map[string]string{"Content-Type": xmlType}, []byte(lockXML))
				statuses = append(statuses, lCode)
				if lCode == http.StatusOK {
					tok := lHdr.Get("Lock-Token")
					uCode, _, _ := send("UNLOCK", prefix+"/"+urlRel, map[string]string{"Lock-Token": tok}, nil)
					statuses = append(statuses, uCode)
				}
			}
		}

		mergeXML := fmt.Sprintf(`<D:merge xmlns:D="DAV:"><D:source><D:href>%s/!svn/txn/%s</D:href></D:source></D:merge>`, prefix, txn)
		mCode, _, _ := send("MERGE", prefix, map[string]string{"Content-Type": xmlType}, []byte(mergeXML))
		statuses = append(statuses, mCode)
		if mCode != http.StatusOK {
			_, _, _ = send(http.MethodDelete, prefix+"/!svn/txn/"+txn, nil, nil)
		}
		return statuses, time.Since(t0)
	}

	apCodes, apDur := execSide(o.apacheBase)
	gsCodes, gsDur := execSide(o.goBase)
	o.perf.recordPair(apDur, gsDur)
	if len(apCodes) != len(gsCodes) {
		tb.Fatalf("mutation status count mismatch: apache=%v gosvn=%v", apCodes, gsCodes)
	}
	for i := range apCodes {
		if apCodes[i] != gsCodes[i] {
			tb.Fatalf("mutation step %d status mismatch: apache=%v gosvn=%v (plan=%+v)", i, apCodes, gsCodes, plan)
		}
	}
}

// TestOracleDifferentialMutationFuzzSeeds runs deterministic multi-step HTTPv2
// write/lock mutation plans on isolated per-seed repositories under a single
// persistent Apache httpd + gosvn-httpd pair, asserting step-by-step HTTP
// status parity, canonical dump equivalence, and svnadmin verify.
func TestOracleDifferentialMutationFuzzSeeds(t *testing.T) {
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	oracle := startPersistentFuzzOracle(t, "mutation-v2", false)

	for i := range 12 {
		seed := deterministicSeedBytes(uint64(100+i), 0x6461766d7574, 24)
		plan := decodeFuzzMutationPlan(seed)
		repoName, apRepo, goRepo := oracle.createIsolatedRepoPair(t)
		oracle.runHTTPv2MutationPlan(t, repoName, plan)
		testutil.AssertEquivalentRepoDumps(t, "apache-"+repoName, apRepo, "gosvn-"+repoName, goRepo)
		if out, err := exec.CommandContext(t.Context(), svnadmin, "verify", "-q", goRepo).CombinedOutput(); err != nil { //nolint:gosec // local svnadmin
			t.Fatalf("svnadmin verify %s: %v\n%s", goRepo, err, out)
		}
	}
}

// FuzzOracleDAVMutationParity fuzzes multi-step HTTPv2 transaction/lock
// mutation plans against a persistent Apache httpd + mod_dav_svn and
// gosvn-httpd pair using isolated per-iteration repositories:
//
//	go test -tags integration -run '^$' -fuzz='^FuzzOracleDAVMutationParity$' -fuzztime=30s ./server/dav
func FuzzOracleDAVMutationParity(f *testing.F) {
	svnadmin := testutil.RequireTool(f, "svnadmin", "GOSVN_SVNADMIN")
	oracle := startPersistentFuzzOracle(f, "FuzzOracleDAVMutationParity", false)
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{5, 4, 3, 2, 1, 0, 9, 8})

	f.Fuzz(func(t *testing.T, seed []byte) {
		plan := decodeFuzzMutationPlan(seed)
		repoName, apRepo, goRepo := oracle.createIsolatedRepoPair(t)
		t.Cleanup(func() {
			_ = os.RemoveAll(apRepo)
			_ = os.RemoveAll(goRepo)
		})
		oracle.runHTTPv2MutationPlan(t, repoName, plan)
		testutil.AssertEquivalentRepoDumps(t, "apache-"+repoName, apRepo, "gosvn-"+repoName, goRepo)
		if out, err := exec.CommandContext(t.Context(), svnadmin, "verify", "-q", goRepo).CombinedOutput(); err != nil { //nolint:gosec // local svnadmin
			t.Fatalf("svnadmin verify %s: %v\n%s", goRepo, err, out)
		}
	})
}
