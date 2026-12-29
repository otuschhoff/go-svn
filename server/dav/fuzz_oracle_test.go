package dav

import (
	"encoding/xml"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/radav/davxml"
)

const (
	maxDiffFuzzBodyBytes = 16 << 10
	maxMutationSteps     = 6
	maxPerfRingSamples   = 8192
)

// fuzzWireSpec represents one deterministic, grammar-guided WebDAV wire request
// decoded from a fuzz byte stream for differential oracle testing.
type fuzzWireSpec struct {
	Method   string
	Path     string
	Headers  map[string]string
	Body     []byte
	SendAuth bool
}

type rawFuzzResp struct {
	Status   int
	Header   http.Header
	Body     []byte
	Duration time.Duration
}

type fuzzByteCursor struct {
	data []byte
	pos  int
}

func (c *fuzzByteCursor) next() byte {
	if len(c.data) == 0 {
		return 0
	}
	b := c.data[c.pos%len(c.data)]
	c.pos++
	return b
}

func (c *fuzzByteCursor) rest(limit int) []byte {
	if c.pos >= len(c.data) || limit <= 0 {
		return nil
	}
	rem := c.data[c.pos:]
	if len(rem) > limit {
		rem = rem[:limit]
	}
	return slices.Clone(rem)
}

// decodeFuzzWireSpec deterministically translates an arbitrary fuzz seed into a
// protocol-valid or boundary-testing read/control WebDAV wire request targeting
// "/svn/basic..." on both servers.
func decodeFuzzWireSpec(seed []byte) fuzzWireSpec {
	cur := fuzzByteCursor{data: seed}
	methods := [...]string{
		http.MethodOptions,
		http.MethodGet,
		http.MethodHead,
		"PROPFIND",
		"REPORT",
	}
	method := methods[int(cur.next())%len(methods)]
	sendAuth := cur.next()%5 != 0 // Exercise both authenticated (80%) and 401 challenge (20%) paths.
	path := selectFuzzResourcePath(method, &cur)
	headers := make(map[string]string, 4)

	if method == "PROPFIND" {
		depths := [...]string{"0", "1"}
		headers[davxml.Depth] = depths[int(cur.next())%len(depths)]
	}
	switch cur.next() % 4 {
	case 1:
		headers["Accept-Encoding"] = "svndiff"
	case 2:
		headers["Accept-Encoding"] = "svndiff1;q=0.9, svndiff;q=0.5"
	}
	if method == http.MethodGet && strings.HasPrefix(path, "/svn/basic/!svn/rvr/") && strings.HasSuffix(path, "/trunk/README.txt") && cur.next()%2 == 0 {
		headers["X-SVN-VR-Base"] = "/svn/basic/!svn/rvr/2/trunk/README.txt"
		headers["Accept-Encoding"] = "svndiff"
	}
	if (method == http.MethodGet || method == http.MethodHead) && strings.HasSuffix(path, "/trunk/README.txt") && !strings.Contains(path, "?") && cur.next()%3 == 0 {
		headers["If-None-Match"] = `"4//trunk/README.txt"`
	}

	body, ctype := selectFuzzWireBody(method, path, &cur)
	if ctype != "" {
		headers["Content-Type"] = ctype
	}
	return fuzzWireSpec{
		Method:   method,
		Path:     path,
		Headers:  headers,
		Body:     body,
		SendAuth: sendAuth,
	}
}

func selectFuzzResourcePath(method string, cur *fuzzByteCursor) string {
	if method == "REPORT" {
		reportTargets := [...]string{
			"",
			"/!svn/me",
			"/!svn/vcc/default",
			"/!svn/bc/4",
		}
		return "/svn/basic" + reportTargets[int(cur.next())%len(reportTargets)]
	}
	revs := [...]string{"2", "3", "4", "99"}
	rev := revs[int(cur.next())%len(revs)]
	leafs := [...]string{
		"",
		"/trunk",
		"/trunk/",
		"/trunk/README.txt",
		"/trunk/missing.txt",
		"/tags",
		"/tags/",
	}
	leaf := leafs[int(cur.next())%len(leafs)]
	var suffix string
	switch cur.next() % 6 {
	case 0:
		suffix = leaf
	case 1:
		suffix = "/!svn/vcc/default"
	case 2:
		suffix = "/!svn/rvr/" + rev + leaf
	case 3:
		suffix = "/!svn/rev/" + rev
	case 4:
		suffix = "/!svn/bc/" + rev + leaf
	case 5:
		suffix = "/!svn/bln/" + rev
	}
	if method != "PROPFIND" && cur.next()%4 == 0 && !strings.Contains(suffix, "!svn") && suffix != "" && !strings.HasSuffix(suffix, "/") {
		queries := [...]string{"?p=2", "?r=2", "?p=2&r=2"}
		suffix += queries[int(cur.next())%len(queries)]
	}
	return "/svn/basic" + suffix
}

func selectFuzzWireBody(method, path string, cur *fuzzByteCursor) ([]byte, string) {
	switch method {
	case http.MethodOptions:
		if cur.next()&1 == 0 || strings.Contains(path, "!svn/") {
			return nil, ""
		}
		return []byte(`<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`), xmlType
	case http.MethodGet, http.MethodHead:
		return nil, ""
	case "PROPFIND":
		templates := [...][]byte{
			[]byte(`<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`),
			[]byte(`<D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>`),
			[]byte(`<D:propfind xmlns:D="DAV:" xmlns:V="http://subversion.tigris.org/xmlns/dav/"><D:prop><D:resourcetype/><D:version-name/><V:md5-checksum/><V:sha1-checksum/><D:lockdiscovery/></D:prop></D:propfind>`),
			[]byte(`<D:propfind xmlns:D="DAV:"><D:prop><D:nonexistent-prop/></D:prop></D:propfind>`),
		}
		return templates[int(cur.next())%len(templates)], xmlType
	case "REPORT":
		if strings.HasSuffix(path, "/!svn/vcc/default") {
			return []byte(`<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-04T00:00:00.000000Z</D:creationdate></S:dated-rev-report>`), xmlType
		}
		reports := [...][]byte{
			[]byte(`<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-04T00:00:00.000000Z</D:creationdate></S:dated-rev-report>`),
			[]byte(`<S:get-locations xmlns:S="svn:"><S:path>trunk/README.txt</S:path><S:peg-revision>4</S:peg-revision><S:location-revision>2</S:location-revision></S:get-locations>`),
			[]byte(`<S:get-location-segments xmlns:S="svn:"><S:path>trunk/README.txt</S:path><S:peg-revision>4</S:peg-revision><S:start-revision>4</S:start-revision><S:end-revision>2</S:end-revision></S:get-location-segments>`),
			[]byte(`<S:get-deleted-rev-report xmlns:S="svn:"><S:path>trunk/run.sh</S:path><S:peg-revision>3</S:peg-revision><S:end-revision>4</S:end-revision></S:get-deleted-rev-report>`),
			[]byte(`<S:get-locks-report xmlns:S="svn:" depth="infinity"/>`),
			[]byte(`<S:inherited-props-report xmlns:S="svn:"><S:revision>4</S:revision><S:path>trunk/README.txt</S:path></S:inherited-props-report>`),
			[]byte(`<S:mergeinfo-report xmlns:S="svn:"><S:revision>4</S:revision><S:inherit>explicit</S:inherit><S:path>trunk</S:path></S:mergeinfo-report>`),
			[]byte(`<S:list-report xmlns:S="svn:"><S:revision>4</S:revision><S:path>trunk</S:path><S:depth>immediates</S:depth></S:list-report>`),
			[]byte(`<S:log-report xmlns:S="svn:"><S:start-revision>4</S:start-revision><S:end-revision>1</S:end-revision><S:discover-changed-paths/><S:path>trunk</S:path></S:log-report>`),
			[]byte(`<S:file-revs-report xmlns:S="svn:"><S:start-revision>2</S:start-revision><S:end-revision>4</S:end-revision><S:path>trunk/README.txt</S:path></S:file-revs-report>`),
		}
		return reports[int(cur.next())%len(reports)], xmlType
	default:
		if rem := cur.rest(maxDiffFuzzBodyBytes); len(rem) > 0 {
			return rem, xmlType
		}
		return nil, ""
	}
}

type fuzzMutationOp uint8

const (
	fuzzOpMkcol fuzzMutationOp = iota
	fuzzOpPut
	fuzzOpProppatch
	fuzzOpCopy
	fuzzOpDelete
	fuzzOpLockUnlock
)

// fuzzMutationStep describes one deterministic repository write or lock step
// executed against isolated per-iteration repositories on both servers.
type fuzzMutationStep struct {
	Op       fuzzMutationOp
	RelPath  string
	PropName string
	Payload  []byte
}

func decodeFuzzMutationPlan(seed []byte) []fuzzMutationStep {
	cur := fuzzByteCursor{data: seed}
	nSteps := int(cur.next()%maxMutationSteps) + 1
	files := [...]string{"trunk/f1.txt", "trunk/f2.txt", "trunk/space name.txt"}
	dirs := [...]string{"trunk/sub1", "trunk/sub2", "branches/exp"}
	props := [...]string{"k1", "k2", "svn:mime-type", "svn:eol-style"}

	steps := make([]fuzzMutationStep, 0, nSteps)
	seenMkcol := make(map[string]bool)
	usedDelete := false
	for range nSteps {
		op := fuzzMutationOp(cur.next() % 6)
		step := fuzzMutationStep{Op: op}
		switch op {
		case fuzzOpMkcol:
			dir := dirs[int(cur.next())%len(dirs)]
			if seenMkcol[dir] {
				step.Op = fuzzOpPut
				step.RelPath = files[int(cur.next())%len(files)]
				step.Payload = []byte("fuzz-dup-fallback\n")
				break
			}
			seenMkcol[dir] = true
			step.RelPath = dir
		case fuzzOpPut:
			step.RelPath = files[int(cur.next())%len(files)]
			// Keep payload printable ASCII/UTF-8 bytes for deterministic dump checks.
			step.Payload = []byte("fuzz-content-" + strconv.Itoa(int(cur.next())) + "\nline-2\n")
		case fuzzOpProppatch:
			step.RelPath = "trunk/README.txt"
			step.PropName = props[int(cur.next())%len(props)]
			switch step.PropName {
			case "svn:eol-style":
				step.Payload = []byte("native")
			case "svn:mime-type":
				step.Payload = []byte("text/plain")
			default:
				step.Payload = []byte("val-" + strconv.Itoa(int(cur.next()%10)))
			}
		case fuzzOpCopy:
			step.RelPath = "trunk/copied-" + strconv.Itoa(int(cur.next()%4)) + ".txt"
		case fuzzOpDelete:
			// Delete existing empty directory /tags from basic.dump at most once per txn.
			if usedDelete {
				step.Op = fuzzOpPut
				step.RelPath = "trunk/extra.txt"
				step.Payload = []byte("extra\n")
				break
			}
			usedDelete = true
			step.RelPath = "tags"
		case fuzzOpLockUnlock:
			step.RelPath = "trunk/README.txt"
			step.Payload = []byte("lock-owner-" + strconv.Itoa(int(cur.next()%4)))
		}
		steps = append(steps, step)
	}
	return steps
}

type fuzzXMLNode struct {
	XMLName  xml.Name
	Attrs    []xml.Attr    `xml:",any,attr"`
	Text     string        `xml:",chardata"`
	Children []fuzzXMLNode `xml:",any"`
}

func (n fuzzXMLNode) canonical() string {
	var attrs []string
	for _, a := range n.Attrs {
		if a.Name.Space != "xmlns" && a.Name.Local != "xmlns" {
			attrs = append(attrs, fmt.Sprintf("%v=%q", a.Name, a.Value))
		}
	}
	slices.Sort(attrs)
	children := make([]string, 0, len(n.Children))
	for _, c := range n.Children {
		children = append(children, c.canonical())
	}
	if len(children) > 0 && strings.TrimSpace(n.Text) == "" {
		n.Text = ""
	}
	if n.XMLName.Local == "iprop-item" && len(children) > 0 {
		for i := 1; i+1 < len(children); i += 2 {
			children[i] += children[i+1]
			children[i+1] = ""
		}
		slices.Sort(children[1:])
	}
	switch n.XMLName.Local {
	case "prop", "multistatus", "log-item", "file-rev", "get-locations-report":
		slices.Sort(children)
	}
	return fmt.Sprintf("%v%v%q{%s}", n.XMLName, attrs, n.Text, strings.Join(children, "\n"))
}

func canonicalFuzzXML(raw []byte) (string, bool) {
	var parsed fuzzXMLNode
	if err := davxml.PropertyDecoder(raw).Decode(&parsed); err != nil {
		return "", false
	}
	return parsed.canonical(), true
}

func extractFuzzDAVErrorCode(body []byte) string {
	var parsed davxml.Error
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Human.Code)
}

func normalizedHeaderTokens(h http.Header, key string) []string {
	var tokens []string
	for _, raw := range h.Values(key) {
		for tok := range strings.SplitSeq(raw, ",") {
			clean := strings.ToLower(strings.TrimSpace(tok))
			if clean != "" {
				tokens = append(tokens, clean)
			}
		}
	}
	slices.Sort(tokens)
	return slices.Compact(tokens)
}

// compareDifferentialWireResponses compares status codes, HEAD body emptiness,
// <D:error> SVN error codes, protocol/caching headers, and canonical XML bodies
// between Apache httpd + mod_dav_svn (ap) and gosvn-httpd (gs).
func compareDifferentialWireResponses(spec fuzzWireSpec, ap, gs rawFuzzResp) error {
	if ap.Status != gs.Status {
		return fmt.Errorf("status mismatch: apache=%d gosvn=%d (apache errcode=%q, gosvn errcode=%q)",
			ap.Status, gs.Status, extractFuzzDAVErrorCode(ap.Body), extractFuzzDAVErrorCode(gs.Body))
	}
	if spec.Method == http.MethodHead && len(gs.Body) != 0 {
		return fmt.Errorf("gosvn HEAD returned %d-byte body, want 0", len(gs.Body))
	}
	if ap.Status == http.StatusUnauthorized {
		apAuth := ap.Header.Get("WWW-Authenticate") != ""
		gsAuth := gs.Header.Get("WWW-Authenticate") != ""
		if apAuth != gsAuth {
			return fmt.Errorf("401 WWW-Authenticate presence mismatch: apache=%q gosvn=%q",
				ap.Header.Get("WWW-Authenticate"), gs.Header.Get("WWW-Authenticate"))
		}
		return nil
	}
	if ap.Status >= 400 {
		apCode := extractFuzzDAVErrorCode(ap.Body)
		gsCode := extractFuzzDAVErrorCode(gs.Body)
		if apCode != "" && apCode != gsCode {
			return fmt.Errorf("DAV <m:human-readable errcode> mismatch on %d: apache=%s gosvn=%s", ap.Status, apCode, gsCode)
		}
		return nil
	}
	if (spec.Method == http.MethodGet || spec.Method == http.MethodHead) && ap.Status == http.StatusOK {
		if apCC, gsCC := ap.Header.Get("Cache-Control"), gs.Header.Get("Cache-Control"); apCC != "" && apCC != gsCC {
			return fmt.Errorf("Cache-Control mismatch: apache=%q gosvn=%q", apCC, gsCC)
		}
		apVary := normalizedHeaderTokens(ap.Header, "Vary")
		gsVary := normalizedHeaderTokens(gs.Header, "Vary")
		if len(apVary) > 0 && !slices.Equal(apVary, gsVary) {
			return fmt.Errorf("Vary header mismatch: apache=%v gosvn=%v", apVary, gsVary)
		}
	}
	if spec.Method != http.MethodHead && strings.Contains(ap.Header.Get("Content-Type"), "xml") {
		apCanon, apOK := canonicalFuzzXML(ap.Body)
		gsCanon, gsOK := canonicalFuzzXML(gs.Body)
		if apOK && (!gsOK || apCanon != gsCanon) {
			return fmt.Errorf("canonical XML mismatch (gsOK=%t):\n--- apache ---\n%s\n--- gosvn ---\n%s",
				gsOK, ap.Body, gs.Body)
		}
	}
	return nil
}

// renderCurlReproducer formats a standalone POSIX shell curl reproduction
// snippet for both the Apache oracle URL and the gosvn-httpd target URL.
func renderCurlReproducer(apacheBaseURL, gosvnBaseURL string, spec fuzzWireSpec, user, pass string) string {
	var b strings.Builder
	writeOne := func(label, base string) {
		fmt.Fprintf(&b, "# %s\ncurl -i -sS -X %s", label, shellQuoteToken(spec.Method))
		if spec.SendAuth && user != "" {
			fmt.Fprintf(&b, " -u %s", shellQuoteToken(user+":"+pass))
		}
		for _, k := range slices.Sorted(maps.Keys(spec.Headers)) {
			fmt.Fprintf(&b, " -H %s", shellQuoteToken(k+": "+spec.Headers[k]))
		}
		if len(spec.Body) > 0 {
			fmt.Fprintf(&b, " --data-binary %s", shellQuoteToken(string(spec.Body)))
		}
		u := strings.TrimSuffix(base, "/") + spec.Path
		if _, err := url.Parse(u); err != nil {
			u = base
		}
		fmt.Fprintf(&b, " %s\n", shellQuoteToken(u))
	}
	writeOne("apache-httpd", apacheBaseURL)
	writeOne("gosvn-httpd", gosvnBaseURL)
	return b.String()
}

func shellQuoteToken(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// fuzzPerfRecorder tracks differential fuzzing request throughput and paired
// p50/p95 latencies between Apache httpd and gosvn-httpd.
type fuzzPerfRecorder struct {
	label     string
	startedAt time.Time
	mu        sync.Mutex
	count     int
	apTotalNs int64
	gsTotalNs int64
	apSamples []int64
	gsSamples []int64
}

func newFuzzPerfRecorder(label string) *fuzzPerfRecorder {
	return &fuzzPerfRecorder{label: label, startedAt: time.Now()}
}

func (r *fuzzPerfRecorder) recordPair(apDur, gsDur time.Duration) {
	apNs := max(int64(0), apDur.Nanoseconds())
	gsNs := max(int64(0), gsDur.Nanoseconds())
	r.mu.Lock()
	r.count++
	r.apTotalNs += apNs
	r.gsTotalNs += gsNs
	if len(r.apSamples) < maxPerfRingSamples {
		r.apSamples = append(r.apSamples, apNs)
		r.gsSamples = append(r.gsSamples, gsNs)
	}
	r.mu.Unlock()
}

func (r *fuzzPerfRecorder) summary() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count == 0 {
		return ""
	}
	wall := time.Since(r.startedAt)
	apSorted := slices.Clone(r.apSamples)
	gsSorted := slices.Clone(r.gsSamples)
	slices.Sort(apSorted)
	slices.Sort(gsSorted)
	pct := func(s []int64, p int) time.Duration {
		if len(s) == 0 {
			return 0
		}
		idx := min(max((p*len(s)+99)/100-1, 0), len(s)-1)
		return time.Duration(s[idx])
	}
	var reqPerSec, speedup float64
	if wall > 0 {
		reqPerSec = float64(r.count) / wall.Seconds()
	}
	if r.apTotalNs > 0 && r.gsTotalNs > 0 {
		speedup = float64(r.apTotalNs) / float64(r.gsTotalNs)
	}
	return fmt.Sprintf(
		"diff-fuzz perf [%s]: pairs=%d wall=%s rate=%.1f pairs/s apache(p50=%s,p95=%s) gosvn(p50=%s,p95=%s) speedup=%.2fx",
		r.label, r.count, wall.Round(time.Millisecond), reqPerSec,
		pct(apSorted, 50), pct(apSorted, 95),
		pct(gsSorted, 50), pct(gsSorted, 95),
		speedup,
	)
}

func TestFuzzWireSpecAndMutationPlanDeterminism(t *testing.T) {
	t.Parallel()
	for i := range 64 {
		seed := []byte{byte(i), byte(i * 7), byte(i * 13), 'x', 'm', 'l'}
		s1 := decodeFuzzWireSpec(seed)
		s2 := decodeFuzzWireSpec(seed)
		if s1.Method != s2.Method || s1.Path != s2.Path || !maps.Equal(s1.Headers, s2.Headers) || string(s1.Body) != string(s2.Body) {
			t.Fatalf("seed %d decoded non-deterministically", i)
		}
		if !strings.HasPrefix(s1.Path, "/svn/basic") || len(s1.Body) > maxDiffFuzzBodyBytes {
			t.Fatalf("seed %d out-of-bounds spec: path=%q bodyLen=%d", i, s1.Path, len(s1.Body))
		}
		plan := decodeFuzzMutationPlan(seed)
		if len(plan) < 1 || len(plan) > maxMutationSteps {
			t.Fatalf("seed %d plan len = %d, want 1..%d", i, len(plan), maxMutationSteps)
		}
	}
	emptySpec := decodeFuzzWireSpec(nil)
	if emptySpec.Method == "" || !strings.HasPrefix(emptySpec.Path, "/svn/basic") {
		t.Fatalf("unexpected empty seed spec: %+v", emptySpec)
	}
}

func TestCompareDifferentialWireResponsesReproducerAndPerf(t *testing.T) {
	t.Parallel()
	spec := fuzzWireSpec{
		Method:   "PROPFIND",
		Path:     "/svn/basic/trunk",
		Headers:  map[string]string{"Depth": "0", "Content-Type": xmlType},
		Body:     []byte(`<D:propfind xmlns:D="DAV:"><D:prop><D:version-name/></D:prop></D:propfind>`),
		SendAuth: true,
	}

	// Prefix-agnostic XML multistatus with reordered <D:prop> children must match.
	apXML := []byte(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:lp1="DAV:"><D:response><D:href>/svn/basic/trunk/</D:href><D:propstat><D:prop><lp1:version-name>4</lp1:version-name><lp1:creator-displayname>alice</lp1:creator-displayname></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
	gsXML := []byte(`<?xml version="1.0" encoding="utf-8"?><ns0:multistatus xmlns:ns0="DAV:"><ns0:response><ns0:href>/svn/basic/trunk/</ns0:href><ns0:propstat><ns0:prop><ns0:creator-displayname>alice</ns0:creator-displayname><ns0:version-name>4</ns0:version-name></ns0:prop><ns0:status>HTTP/1.1 200 OK</ns0:status></ns0:propstat></ns0:response></ns0:multistatus>`)
	hdr := http.Header{"Content-Type": []string{xmlType}}
	if err := compareDifferentialWireResponses(spec,
		rawFuzzResp{Status: http.StatusMultiStatus, Header: hdr, Body: apXML},
		rawFuzzResp{Status: http.StatusMultiStatus, Header: hdr, Body: gsXML},
	); err != nil {
		t.Fatalf("equivalent XML flagged as mismatch: %v", err)
	}

	// Status mismatch and <D:error> errcode mismatch must be caught.
	if err := compareDifferentialWireResponses(spec,
		rawFuzzResp{Status: http.StatusNotFound},
		rawFuzzResp{Status: http.StatusBadRequest},
	); err == nil {
		t.Fatal("expected status mismatch error")
	}
	apErrBody := []byte(`<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:" xmlns:m="http://subversion.tigris.org/xmlns/dav/"><m:human-readable errcode="160013">missing</m:human-readable></D:error>`)
	gsErrBody := []byte(`<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:" xmlns:m="http://subversion.tigris.org/xmlns/dav/"><m:human-readable errcode="160006">bad rev</m:human-readable></D:error>`)
	if err := compareDifferentialWireResponses(spec,
		rawFuzzResp{Status: http.StatusNotFound, Body: apErrBody},
		rawFuzzResp{Status: http.StatusNotFound, Body: gsErrBody},
	); err == nil {
		t.Fatal("expected errcode mismatch error")
	}

	// HEAD non-empty body and Vary mismatch must be caught.
	headSpec := fuzzWireSpec{Method: http.MethodHead, Path: "/svn/basic/trunk/README.txt"}
	if err := compareDifferentialWireResponses(headSpec,
		rawFuzzResp{Status: http.StatusOK},
		rawFuzzResp{Status: http.StatusOK, Body: []byte("non-empty")},
	); err == nil {
		t.Fatal("expected HEAD body error")
	}
	getSpec := fuzzWireSpec{Method: http.MethodGet, Path: "/svn/basic/trunk/README.txt"}
	if err := compareDifferentialWireResponses(getSpec,
		rawFuzzResp{Status: http.StatusOK, Header: http.Header{"Vary": []string{"Accept-Encoding"}, "Cache-Control": []string{"max-age=0"}}},
		rawFuzzResp{Status: http.StatusOK, Header: http.Header{"Vary": []string{"Origin"}, "Cache-Control": []string{"max-age=0"}}},
	); err == nil {
		t.Fatal("expected Vary mismatch error")
	}

	repro := renderCurlReproducer("http://127.0.0.1:18080", "http://127.0.0.1:18081", spec, "alice", "sec'ret")
	if !strings.Contains(repro, "curl -i -sS -X 'PROPFIND'") || !strings.Contains(repro, `'\''`) {
		t.Fatalf("unexpected curl reproducer:\n%s", repro)
	}

	rec := newFuzzPerfRecorder("unit")
	if rec.summary() != "" {
		t.Fatalf("expected empty summary before recording, got %q", rec.summary())
	}
	for range 10 {
		rec.recordPair(4*time.Millisecond, 2*time.Millisecond)
	}
	if sum := rec.summary(); !strings.Contains(sum, "speedup=2.00x") {
		t.Fatalf("unexpected perf summary: %q", sum)
	}
}
