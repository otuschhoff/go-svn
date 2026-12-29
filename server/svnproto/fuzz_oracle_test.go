package svnproto

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/rasvn"
)

// svnProtoFuzzSpec describes a deterministic, single-command ra_svn query
// synthesized from a fuzz byte slice for differential comparison between
// Apache svnserve and gosvnserve.
type svnProtoFuzzSpec struct {
	Category    string
	CommandWire string
	AuthUser    string
	AuthKey     string
}

type protoFuzzCursor struct {
	data []byte
	pos  int
}

func (c *protoFuzzCursor) next() byte {
	if len(c.data) == 0 {
		return 0
	}
	b := c.data[c.pos%len(c.data)]
	c.pos++
	return b
}

func formatRASVNStr(s string) string {
	return fmt.Sprintf("%d:%s", len(s), s)
}

func decodeSVNProtoFuzzSpec(seed []byte) svnProtoFuzzSpec {
	cur := protoFuzzCursor{data: seed}
	paths := [...]string{
		"",
		"trunk",
		"trunk/README.txt",
		"trunk/run.sh",
		"branches",
		"missing/does-not-exist.txt",
	}
	revs := [...]int{0, 1, 2, 3, 4, 99}
	depths := [...]string{"empty", "files", "immediates", "infinity"}

	p := paths[int(cur.next())%len(paths)]
	r := revs[int(cur.next())%len(revs)]
	dep := depths[int(cur.next())%len(depths)]
	pTok := formatRASVNStr(p)

	user, authKey := "alice", "fixture"
	switch cur.next() % 5 {
	case 0:
		user, authKey = "", "" // anonymous
	case 1:
		user, authKey = "bob", "fixture" // partial-access reader
	}

	switch cur.next() % 10 {
	case 0:
		return svnProtoFuzzSpec{
			Category:    "Wire:get-latest-rev",
			CommandWire: "( get-latest-rev ( ) ) ",
			AuthUser:    user,
			AuthKey:     authKey,
		}
	case 1:
		return svnProtoFuzzSpec{
			Category:    "Wire:check-path",
			CommandWire: fmt.Sprintf("( check-path ( %s ( %d ) ) ) ", pTok, r),
			AuthUser:    user,
			AuthKey:     authKey,
		}
	case 2:
		return svnProtoFuzzSpec{
			Category:    "Wire:stat",
			CommandWire: fmt.Sprintf("( stat ( %s ( %d ) ) ) ", pTok, r),
			AuthUser:    user,
			AuthKey:     authKey,
		}
	case 3:
		return svnProtoFuzzSpec{
			Category:    "Wire:get-dir",
			CommandWire: fmt.Sprintf("( get-dir ( %s ( %d ) true true ( kind size has-props created-rev time last-author ) ) ) ", pTok, r),
			AuthUser:    user,
			AuthKey:     authKey,
		}
	case 4:
		return svnProtoFuzzSpec{
			Category:    "Wire:get-iprops",
			CommandWire: fmt.Sprintf("( get-iprops ( %s ( %d ) ) ) ", pTok, r),
			AuthUser:    user,
			AuthKey:     authKey,
		}
	case 5:
		return svnProtoFuzzSpec{
			Category:    "Wire:get-locks",
			CommandWire: fmt.Sprintf("( get-locks ( %s ( %s ) ) ) ", pTok, dep),
			AuthUser:    user,
			AuthKey:     authKey,
		}
	case 6:
		return svnProtoFuzzSpec{
			Category:    "Wire:get-locations",
			CommandWire: fmt.Sprintf("( get-locations ( %s %d ( 1 %d ) ) ) ", pTok, max(1, min(r, 4)), max(1, min(r, 4))),
			AuthUser:    user,
			AuthKey:     authKey,
		}
	case 7:
		return svnProtoFuzzSpec{
			Category:    "Wire:get-mergeinfo",
			CommandWire: fmt.Sprintf("( get-mergeinfo ( ( %s ) ( %d ) explicit false ) ) ", pTok, r),
			AuthUser:    user,
			AuthKey:     authKey,
		}
	case 8:
		return svnProtoFuzzSpec{
			Category:    "Wire:dated-rev",
			CommandWire: "( get-dated-rev ( 27:2020-01-04T01:00:00.000000Z ) ) ",
			AuthUser:    user,
			AuthKey:     authKey,
		}
	default:
		return svnProtoFuzzSpec{
			Category:    "Wire:log",
			CommandWire: fmt.Sprintf("( log ( ( %s ) ( %d ) ( 1 ) true false 10 false all-revprops ( ) ) ) ", pTok, max(1, r)),
			AuthUser:    user,
			AuthKey:     authKey,
		}
	}
}

// parsedCommandOutcome captures the normalized result of one ra_svn command
// response ("success" with canonicalized tuple items, or "failure" with the
// primary numeric APR/SVN error code).
type parsedCommandOutcome struct {
	Status        string
	PrimaryErrNum uint64
	Canonical     string
}

func parseCommandOutcome(raw []byte) (parsedCommandOutcome, error) {
	rd := rasvn.NewReader(bytes.NewReader(raw))
	item, err := rd.Decode()
	if err != nil {
		return parsedCommandOutcome{}, fmt.Errorf("decode response item: %w", err)
	}
	return parseCommandOutcomeItem(item)
}

func parseCommandOutcomeItem(item rasvn.Item) (parsedCommandOutcome, error) {
	if item.Kind != rasvn.ListKind || len(item.List) < 2 || item.List[0].Kind != rasvn.WordKind {
		return parsedCommandOutcome{}, fmt.Errorf("unexpected response envelope kind=%v", item.Kind)
	}
	status := item.List[0].Word
	if status == "failure" {
		if item.List[1].Kind != rasvn.ListKind || len(item.List[1].List) == 0 {
			return parsedCommandOutcome{Status: "failure"}, nil
		}
		firstErr := item.List[1].List[0]
		var code uint64
		if firstErr.Kind == rasvn.ListKind && len(firstErr.List) > 0 && firstErr.List[0].Kind == rasvn.NumberKind {
			code = firstErr.List[0].Number
		}
		return parsedCommandOutcome{Status: "failure", PrimaryErrNum: code}, nil
	}
	canon := canonicalizeRASVNItem(item.List[1])
	return parsedCommandOutcome{Status: status, Canonical: formatCanonicalItem(canon)}, nil
}

// canonicalizeRASVNItem recursively sorts unordered key/value and dirent lists
// (which Apache svnserve emits in APR hash order) so semantic equivalence can
// be checked deterministically.
func canonicalizeRASVNItem(it rasvn.Item) rasvn.Item {
	if it.Kind != rasvn.ListKind {
		return it
	}
	children := make([]rasvn.Item, len(it.List))
	for i, child := range it.List {
		children[i] = canonicalizeRASVNItem(child)
	}
	if allKeyedSublists(children) {
		slices.SortFunc(children, func(a, b rasvn.Item) int {
			return cmp.Compare(string(a.List[0].String), string(b.List[0].String))
		})
	}
	return rasvn.Item{Kind: rasvn.ListKind, List: children}
}

func allKeyedSublists(items []rasvn.Item) bool {
	if len(items) < 2 {
		return false
	}
	allTwoTupleListVal := true
	for _, it := range items {
		if it.Kind != rasvn.ListKind || len(it.List) < 2 || it.List[0].Kind != rasvn.StringKind {
			return false
		}
		if len(it.List) != 2 || it.List[1].Kind != rasvn.ListKind {
			allTwoTupleListVal = false
		}
	}
	// Preserve order for 2-tuple ( <path:string> ( <proplist> ) ) lists such as
	// get-iprops responses, where root-to-child ancestor order is semantically
	// significant in the ra_svn wire protocol.
	return !allTwoTupleListVal
}

func formatCanonicalItem(it rasvn.Item) string {
	switch it.Kind {
	case rasvn.NumberKind:
		return fmt.Sprintf("N:%d", it.Number)
	case rasvn.WordKind:
		return "W:" + it.Word
	case rasvn.StringKind:
		return fmt.Sprintf("S:%q", string(it.String))
	case rasvn.ListKind:
		parts := make([]string, len(it.List))
		for i, c := range it.List {
			parts[i] = formatCanonicalItem(c)
		}
		return "(" + fmt.Sprintf("%v", parts) + ")"
	default:
		return "?"
	}
}

func compareCommandOutcomes(ap, gs parsedCommandOutcome) error {
	if ap.Status != gs.Status {
		return fmt.Errorf("status mismatch: apache=%q (err=%d) gosvn=%q (err=%d)",
			ap.Status, ap.PrimaryErrNum, gs.Status, gs.PrimaryErrNum)
	}
	if ap.Status == "failure" {
		if ap.PrimaryErrNum != gs.PrimaryErrNum {
			return fmt.Errorf("SVN error code mismatch: apache=%d gosvn=%d", ap.PrimaryErrNum, gs.PrimaryErrNum)
		}
		return nil
	}
	if ap.Canonical != gs.Canonical {
		return fmt.Errorf("success payload mismatch:\napache: %s\ngosvn:  %s", ap.Canonical, gs.Canonical)
	}
	return nil
}

func TestDecodeAndCompareSVNProtoFuzzOutcomes(t *testing.T) {
	t.Parallel()

	// Exercise all 10 decoded command categories deterministically.
	seen := make(map[string]bool)
	for i := range 64 {
		spec := decodeSVNProtoFuzzSpec([]byte{byte(i), byte(i * 3), byte(i * 7), byte(i * 11), byte(i)})
		seen[spec.Category] = true
	}
	if len(seen) != 10 {
		t.Fatalf("decoded %d distinct categories, want all 10: %v", len(seen), seen)
	}

	// Unordered APR proplist / dirent lists must canonicalize identically.
	apRaw := []byte("( success ( 4 ( ( 5:b-key 3:val ) ( 5:a-key 3:val ) ) ) )\n")
	gsRaw := []byte("( success ( 4 ( ( 5:a-key 3:val ) ( 5:b-key 3:val ) ) ) )\n")
	apOut, err := parseCommandOutcome(apRaw)
	if err != nil {
		t.Fatal(err)
	}
	gsOut, err := parseCommandOutcome(gsRaw)
	if err != nil {
		t.Fatal(err)
	}
	if cmpErr := compareCommandOutcomes(apOut, gsOut); cmpErr != nil {
		t.Fatalf("expected unordered proplist equality, got %v", cmpErr)
	}

	// Inherited-property ancestor lists ( ( <path> ( <proplist> ) ) ... ) must
	// preserve root-to-child ordering while still canonicalizing inner proplists.
	ipropRootFirst := []byte("( success ( ( ( 0: ( ( 1:b 1:2 ) ( 1:a 1:1 ) ) ) ( 5:trunk ( ( 1:c 1:3 ) ) ) ) ) )\n")
	ipropRootFirstReorderedProps := []byte("( success ( ( ( 0: ( ( 1:a 1:1 ) ( 1:b 1:2 ) ) ) ( 5:trunk ( ( 1:c 1:3 ) ) ) ) ) )\n")
	ipropChildFirst := []byte("( success ( ( ( 5:trunk ( ( 1:c 1:3 ) ) ) ( 0: ( ( 1:a 1:1 ) ( 1:b 1:2 ) ) ) ) ) )\n")
	ip1, err := parseCommandOutcome(ipropRootFirst)
	if err != nil {
		t.Fatal(err)
	}
	ip2, err := parseCommandOutcome(ipropRootFirstReorderedProps)
	if err != nil {
		t.Fatal(err)
	}
	ip3, err := parseCommandOutcome(ipropChildFirst)
	if err != nil {
		t.Fatal(err)
	}
	if cmpErr := compareCommandOutcomes(ip1, ip2); cmpErr != nil {
		t.Fatalf("expected inner iprop proplist reordering to match, got %v", cmpErr)
	}
	if cmpErr := compareCommandOutcomes(ip1, ip3); cmpErr == nil {
		t.Fatal("reversed get-iprops ancestor order was masked by canonicalization")
	}

	// Matching failure error codes compare equal regardless of server-specific path wording;
	// mismatched error codes fail closed.
	apFail, err := parseCommandOutcome([]byte("( failure ( ( 160013 " + formatRASVNStr("File not found: /miss") + " 4:fs.c 10 ) ) )\n"))
	if err != nil {
		t.Fatal(err)
	}
	gsFailSame, err := parseCommandOutcome([]byte("( failure ( ( 160013 " + formatRASVNStr("not found /miss") + " 0: 0 ) ) )\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cmpErr := compareCommandOutcomes(apFail, gsFailSame); cmpErr != nil {
		t.Fatalf("matching failure codes unexpectedly differed: %v", cmpErr)
	}
	gsFailDiff, err := parseCommandOutcome([]byte("( failure ( ( 160006 " + formatRASVNStr("No such rev") + " 0: 0 ) ) )\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := compareCommandOutcomes(apFail, gsFailDiff); err == nil {
		t.Fatal("mismatched SVN error codes unexpectedly succeeded")
	}
	if err := compareCommandOutcomes(apOut, gsFailSame); err == nil {
		t.Fatal("success vs failure mismatch unexpectedly succeeded")
	}
}
