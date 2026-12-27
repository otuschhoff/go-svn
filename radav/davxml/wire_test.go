package davxml

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestPropertyDecoderAndEncodeValue(t *testing.T) {
	t.Parallel()
	const payload = `<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/" xmlns:S="http://subversion.tigris.org/xmlns/svn/"><C:matrix:root>yes</C:matrix:root><C:a:b:c>multi</C:a:b:c><S:eol-style>LF</S:eol-style></D:prop>`
	var doc struct {
		Items []struct {
			XMLName xml.Name
			Text    string `xml:",chardata"`
		} `xml:",any"`
	}
	if err := PropertyDecoder([]byte(payload)).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Items) != 3 || PropertyName(doc.Items[0].XMLName) != "matrix:root" || PropertyName(doc.Items[1].XMLName) != "a:b:c" || PropertyName(doc.Items[2].XMLName) != "svn:eol-style" {
		t.Fatalf("decoded items = %+v", doc.Items)
	}

	for _, unsafe := range [][]byte{{0xff}, {0x00}, []byte("\ufffe"), []byte("\uffff")} {
		if _, enc := EncodeValue(unsafe); enc != "base64" {
			t.Errorf("EncodeValue(%x) encoding = %q, want base64", unsafe, enc)
		}
	}

	for _, raw := range [][]byte{
		[]byte("LF"),
		[]byte("alice"),
		[]byte("line1\nline2\t\"<&>'"),
		[]byte("café \ufffd"),
	} {
		var want strings.Builder
		if err := xml.EscapeText(&want, raw); err != nil {
			t.Fatal(err)
		}
		got, enc := EncodeValue(raw)
		if enc != "" || got != want.String() {
			t.Fatalf("EncodeValue(%q) = (%q, %q), want (%q, \"\")", raw, got, enc, want.String())
		}
	}
}

func TestPropertyDecoderDeepColonsAndCDATACommentPreservation(t *testing.T) {
	t.Parallel()
	// 22 colons in both custom ("C:") and Subversion ("S:") property names
	// (exceeds legacy 16-pass regexp limit), plus CDATA and XML comments
	// containing literal multiply-qualified tags.
	deepName := "a:b:c:d:e:f:g:h:i:j:k:l:m:n:o:p:q:r:s:t:u:v:w"
	deepSVNWire := WireName("svn:" + deepName)
	payload := `<?xml version="1.0"?><!-- <C:x:y:z>comment</C:x:y:z> -->` +
		`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/" xmlns:S="http://subversion.tigris.org/xmlns/svn/">` +
		`<C:` + deepName + `><![CDATA[<C:raw:tag:here>keep</C:raw:tag:here>]]></C:` + deepName + `>` +
		`<S:` + deepSVNWire.Local + `>svn-multi-colon</S:` + deepSVNWire.Local + `>` +
		`<S:config:global-ignores>*.o</S:config:global-ignores>` +
		`</D:prop>`

	var doc struct {
		Items []struct {
			XMLName xml.Name
			Text    string `xml:",chardata"`
		} `xml:",any"`
	}
	if err := PropertyDecoder([]byte(payload)).Decode(&doc); err != nil {
		t.Fatalf("Decode deep custom/svn properties: %v", err)
	}
	if len(doc.Items) != 3 {
		t.Fatalf("got %d items, want 3", len(doc.Items))
	}
	if got := PropertyName(doc.Items[0].XMLName); got != deepName {
		t.Fatalf("Custom PropertyName = %q, want %q", got, deepName)
	}
	if want := "<C:raw:tag:here>keep</C:raw:tag:here>"; doc.Items[0].Text != want {
		t.Fatalf("CDATA text = %q, want %q", doc.Items[0].Text, want)
	}
	if got, want := PropertyName(doc.Items[1].XMLName), "svn:"+deepName; got != want || doc.Items[1].Text != "svn-multi-colon" {
		t.Fatalf("SVN deep PropertyName = (%q, %q), want (%q, \"svn-multi-colon\")", got, doc.Items[1].Text, want)
	}
	if got, want := PropertyName(doc.Items[2].XMLName), "svn:config:global-ignores"; got != want {
		t.Fatalf("SVN 2-colon PropertyName = %q, want %q", got, want)
	}

	// Truncated / malformed XML fragments must never panic in PropertyDecoder.
	for _, frag := range []string{"", "<", "</", "<!", "<!--", "<![CDATA[", "<?", "<1:2:3>", "<<C:a:b:c>"} {
		_ = PropertyDecoder([]byte(frag))
	}
}

func TestPropertyDecoderReversibleLiteralMarkerNonCollision(t *testing.T) {
	t.Parallel()
	// Verify that property names containing literal marker substrings (including
	// overlapping partial prefixes like "foo__svn_esc:bar" vs
	// "foo__svn_esc__svn_esc_c__bar") never collide with colon-containing names
	// across both S: and C: namespaces, including single-byte streaming reads.
	namesAndValues := [][2]string{
		{"svn:foo:bar", "v1"},
		{"svn:foo::bar", "v1a"},
		{"svn:foo:1bar", "v1b"},
		{"svn::lead", "v1c"},
		{"svn:trail:", "v1d"},
		{"svn:foo__svn_colon__bar", "v2"},
		{"svn:foo__svn_esc_c__bar", "v3"},
		{"svn:foo__svn_esc_e__bar", "v4"},
		{"svn:foo__svn_esc_e___c__bar", "v5"},
		{"svn:foo__svn_esc:bar", "v6"},
		{"svn:foo__svn_esc__svn_esc_c__bar", "v7"},
		{"svn:foo__svn_es:bar", "v8"},
		{"svn:____svn_esc:bar", "v9"},
		{"foo:bar", "v10"},
		{"foo::bar", "v10a"},
		{"foo:1bar", "v10b"},
		{"foo:-bar", "v10c"},
		{"foo:.bar", "v10d"},
		{":lead", "v10e"},
		{"trail:", "v10f"},
		{":", "v10g"},
		{"foo__svn_colon__bar", "v11"},
		{"foo__svn_esc_c__bar", "v12"},
		{"foo__svn_esc_e__bar", "v13"},
		{"foo__svn_esc_e___c__bar", "v14"},
		{"foo__svn_esc:bar", "v15"},
		{"foo__svn_esc__svn_esc_c__bar", "v16"},
		{"foo__svn_es:bar", "v17"},
		{"____svn_esc:bar", "v18"},
	}

	var xmlBuf strings.Builder
	xmlBuf.WriteString(`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/" xmlns:S="http://subversion.tigris.org/xmlns/svn/">`)
	for _, pair := range namesAndValues {
		wire := WireName(pair[0])
		prefix := "C"
		if wire.Space == SVNProp {
			prefix = "S"
		}
		xmlBuf.WriteString("<" + prefix + ":" + wire.Local + ">" + pair[1] + "</" + prefix + ":" + wire.Local + ">")
	}
	xmlBuf.WriteString(`</D:prop>`)
	rawXML := []byte(xmlBuf.String())

	for _, mode := range []string{"direct", "one-byte"} {
		var dec *xml.Decoder
		if mode == "direct" {
			dec = PropertyDecoder(rawXML)
		} else {
			dec = xml.NewDecoder(iotest.OneByteReader(&colonEscapeReader{src: rawXML, maxOut: MaxPropertyDecoderOutputBytes}))
		}
		var parsed struct {
			Items []struct {
				XMLName xml.Name
				Text    string `xml:",chardata"`
			} `xml:",any"`
		}
		if err := dec.Decode(&parsed); err != nil {
			t.Fatalf("%s Decode failed: %v", mode, err)
		}
		if len(parsed.Items) != len(namesAndValues) {
			t.Fatalf("%s decoded %d items, want %d", mode, len(parsed.Items), len(namesAndValues))
		}
		seen := make(map[string]string, len(namesAndValues))
		for i, item := range parsed.Items {
			gotName := PropertyName(item.XMLName)
			wantName, wantVal := namesAndValues[i][0], namesAndValues[i][1]
			if gotName != wantName || item.Text != wantVal {
				t.Fatalf("%s item[%d] = (%q, %q), want (%q, %q)", mode, i, gotName, item.Text, wantName, wantVal)
			}
			if prev, dup := seen[gotName]; dup {
				t.Fatalf("%s property name collision on %q (prev=%q, cur=%q)", mode, gotName, prev, item.Text)
			}
			seen[gotName] = item.Text
		}
	}

	// Direct PropertyName fallback on raw unescaped overlapping marker strings
	// (when called without PropertyDecoder) must advance 1 byte and still decode
	// the trailing valid escape token.
	if got := PropertyName(xml.Name{Space: Custom, Local: "foo__svn_esc__svn_esc_c__bar"}); got != "foo__svn_esc:bar" {
		t.Fatalf("direct Custom overlapping fallback = %q, want %q", got, "foo__svn_esc:bar")
	}
	if got := PropertyName(xml.Name{Space: SVNProp, Local: "foo__svn_esc__svn_esc_c__bar"}); got != "svn:foo__svn_esc:bar" {
		t.Fatalf("direct SVNProp overlapping fallback = %q, want %q", got, "svn:foo__svn_esc:bar")
	}
	if got := UnescapeLocal("foo__svn_esc_e___c__bar"); got != "foo__svn_esc_c__bar" {
		t.Fatalf("UnescapeLocal = %q, want %q", got, "foo__svn_esc_c__bar")
	}

	for _, validTag := range []string{
		"eol-style",
		"matrix:root",
		"a:b:c",
		"foo::bar",
		"foo:1bar",
		"foo:-bar",
		"foo:.bar",
		":lead",
		"trail:",
		":",
		"über",
		"über:café",
		"über:1café",
		"_lead:ok-1.2",
	} {
		if !ValidPropertyTag(validTag) {
			t.Errorf("ValidPropertyTag(%q) = false, want true", validTag)
		}
	}
	for _, invalidTag := range []string{
		"",
		"1bad",
		"-bad",
		".bad",
		"·bad",
		"bad/slash",
		"a<b>",
		"a\x00b",
		"\xff",
		"a" + strings.Repeat(":", 170000), // 170 KiB raw < 256 KiB, ~2.2 MiB expanded > MaxPropertyDecoderTagBytes
		strings.Repeat("a", MaxPropertyTagRawBytes-4), // raw local + wire prefix exceeds MaxPropertyTagRawBytes
		strings.Repeat("__svn_esc", 170000),           // exceeds MaxPropertyTagRawBytes and MaxPropertyDecoderTagBytes
	} {
		if ValidPropertyTag(invalidTag) {
			t.Errorf("ValidPropertyTag(len=%d) = true, want false", len(invalidTag))
		}
	}
	if !ValidPropertyTagSyntax(strings.Repeat("a", MaxPropertyTagRawBytes+32)) ||
		!ValidPropertyTagSyntax("über"+strings.Repeat("ä", MaxPropertyTagRawBytes)) ||
		ValidPropertyTagSyntax("odd name") || ValidPropertyTagSyntax("1bad") {
		t.Fatal("unexpected ValidPropertyTagSyntax result")
	}
	// Apache svn 1.15-compatible 10 KiB multi-colon ("a" + 5,000 ":a") and 70 KiB
	// raw names are accepted by ValidPropertyTag and round-trip losslessly.
	for _, nearLimitTag := range []string{
		"a" + strings.Repeat(":a", 5000),
		strings.Repeat("a", 70000),
		strings.Repeat("__svn_esc", 5500),
	} {
		if !ValidPropertyTag(nearLimitTag) {
			t.Fatalf("ValidPropertyTag rejected len=%d tag within 256 KiB raw / 2 MiB expanded budget", len(nearLimitTag))
		}
		var nearDoc struct{ XMLName xml.Name }
		if err := PropertyDecoder([]byte(`<C:` + nearLimitTag + ` xmlns:C="http://subversion.tigris.org/xmlns/custom/">v</C:` + nearLimitTag + `>`)).Decode(&nearDoc); err != nil || PropertyName(nearDoc.XMLName) != nearLimitTag {
			t.Fatalf("ValidPropertyTag(len=%d) round-trip err=%v", len(nearLimitTag), err)
		}
	}
	// Exact boundary-length start/end tags ("C:" + local == MaxPropertyTagRawBytes,
	// where the closing tag "</C:..." has 1 extra '/' byte, as well as exact
	// MaxPropertyDecoderTagBytes expanded length) must decode cleanly on both
	// start and end tags, while +1 byte fails with ErrPropertyTagTooLarge.
	exactRawLocal := strings.Repeat("a", MaxPropertyTagRawBytes-len("C:"))
	var exactRawDoc struct {
		XMLName xml.Name
		Text    string `xml:",chardata"`
	}
	exactRawXML := []byte(`<C:` + exactRawLocal + ` xmlns:C="http://subversion.tigris.org/xmlns/custom/">exact-raw</C:` + exactRawLocal + `>`)
	if err := PropertyDecoder(exactRawXML).Decode(&exactRawDoc); err != nil || PropertyName(exactRawDoc.XMLName) != exactRawLocal || exactRawDoc.Text != "exact-raw" {
		t.Fatalf("exact MaxPropertyTagRawBytes start/end tag decode failed: err=%v text=%q", err, exactRawDoc.Text)
	}
	// Exact expanded limit: "C:" (2 bytes) + 161,319 ":" (161,319 * 13 = 2,097,147) + "aaa" (3) == 2,097,152 == MaxPropertyDecoderTagBytes.
	const exactColons = (MaxPropertyDecoderTagBytes - len("C:")) / len(propertyColonReplacement)
	const exactPad = (MaxPropertyDecoderTagBytes - len("C:")) % len(propertyColonReplacement)
	exactExpLocal := strings.Repeat("a", exactPad) + strings.Repeat(":", exactColons)
	var exactExpDoc struct {
		XMLName xml.Name
		Text    string `xml:",chardata"`
	}
	exactExpXML := []byte(`<C:` + exactExpLocal + ` xmlns:C="http://subversion.tigris.org/xmlns/custom/">exact-exp</C:` + exactExpLocal + `>`)
	if err := PropertyDecoder(exactExpXML).Decode(&exactExpDoc); err != nil || PropertyName(exactExpDoc.XMLName) != exactExpLocal || exactExpDoc.Text != "exact-exp" {
		t.Fatalf("exact MaxPropertyDecoderTagBytes start/end tag decode failed: err=%v text=%q", err, exactExpDoc.Text)
	}
	overByOneExpXML := []byte(`<C:b` + exactExpLocal + ` xmlns:C="http://subversion.tigris.org/xmlns/custom/">x</C:b` + exactExpLocal + `>`)
	if err := PropertyDecoder(overByOneExpXML).Decode(&exactExpDoc); !errors.Is(err, ErrPropertyTagTooLarge) {
		t.Fatalf("expanded +1 byte = %v, want ErrPropertyTagTooLarge", err)
	}
	// Bare "<C: .../>" with no local name is never rewritten by PropertyDecoder
	// and produces an ignored empty PropertyName, while a trailing-colon tag with
	// a literal marker escapes the marker and preserves namespace resolution.
	var emptyLocal struct{ XMLName xml.Name }
	_ = PropertyDecoder([]byte(`<C: xmlns:C="http://subversion.tigris.org/xmlns/custom/"/>`)).Decode(&emptyLocal)
	if got := PropertyName(emptyLocal.XMLName); got != "" {
		t.Fatalf("PropertyName on bare <C:> = %q, want empty", got)
	}
	var nonDefaultTrailing struct{ XMLName xml.Name }
	if err := PropertyDecoder([]byte(`<x__svn_esc_c__: xmlns:C="http://subversion.tigris.org/xmlns/custom/"/>`)).Decode(&nonDefaultTrailing); err != nil {
		t.Fatalf("non-default trailing-colon literal marker decode failed: %v", err)
	}
	if gotSpace, gotLocal := PropertyName(nonDefaultTrailing.XMLName), UnescapeLocal(nonDefaultTrailing.XMLName.Local); gotSpace != "" || gotLocal != "x__svn_esc_c__:" {
		t.Fatalf("non-default <x__svn_esc_c__:> = (%q, %q), want (\"\", \"x__svn_esc_c__:\")", gotSpace, gotLocal)
	}
	if hasTagNeedingEscape([]byte(`<plain: xmlns="http://subversion.tigris.org/xmlns/custom/">v</plain:>`)) {
		t.Fatal("hasTagNeedingEscape(<plain:>) = true, want false when no literal marker is present")
	}
}

func TestPropertyDecoderUnicodeAndDefaultNamespaceEquivalence(t *testing.T) {
	t.Parallel()
	// Unicode prefixes (<é:...>), Unicode local names (<C:über...>), and
	// unprefixed default-namespace tags (<foo__svn_esc_c__bar xmlns="..."/>,
	// leading-colon <:...>, and trailing-colon <x__svn_esc_c__: xmlns="..."/>)
	// must all decode to the exact same PropertyName as standard prefixed tags
	// and never collide with multi-colon <C:x::>.
	payload := []byte(`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/" xmlns:S="http://subversion.tigris.org/xmlns/svn/" xmlns:é="http://subversion.tigris.org/xmlns/custom/" xmlns:ś="http://subversion.tigris.org/xmlns/svn/">` +
		`<é:foo__svn_esc_c__bar>u-prefix-lit</é:foo__svn_esc_c__bar>` +
		`<é:foo:bar>u-prefix-colon</é:foo:bar>` +
		`<C:über__svn_esc_c__bar>u-local-lit</C:über__svn_esc_c__bar>` +
		`<C:über:café>u-local-colon</C:über:café>` +
		`<ś:über__svn_esc_c__bar>svn-u-lit</ś:über__svn_esc_c__bar>` +
		`<ś:über:café>svn-u-colon</ś:über:café>` +
		`<foo__svn_esc_c__bar xmlns="http://subversion.tigris.org/xmlns/custom/">default-ns-custom</foo__svn_esc_c__bar>` +
		`<empty__svn_esc_c__self xmlns="http://subversion.tigris.org/xmlns/custom/"/>` +
		`<foo__svn_esc_c__bar xmlns="http://subversion.tigris.org/xmlns/svn/">default-ns-svn</foo__svn_esc_c__bar>` +
		`<:foo__svn_esc_c__bar xmlns="http://subversion.tigris.org/xmlns/custom/">lead-colon-lit</:foo__svn_esc_c__bar>` +
		`<:foo:bar xmlns="http://subversion.tigris.org/xmlns/custom/">lead-colon-multi</:foo:bar>` +
		`<x__svn_esc_c__: xmlns="http://subversion.tigris.org/xmlns/custom/">trail-colon-lit-c</x__svn_esc_c__:>` +
		`<x__svn_esc_e__: xmlns="http://subversion.tigris.org/xmlns/custom/">trail-colon-lit-e</x__svn_esc_e__:>` +
		`<x__svn_esc_c__: xmlns="http://subversion.tigris.org/xmlns/custom/"/>` +
		`<:x__svn_esc_c__: xmlns="http://subversion.tigris.org/xmlns/custom/">both-colon-lit</:x__svn_esc_c__:>` +
		`<x__svn_esc_c__: xmlns="http://subversion.tigris.org/xmlns/svn/">svn-trail-colon-lit</x__svn_esc_c__:>` +
		`<plain: xmlns="http://subversion.tigris.org/xmlns/custom/">trail-colon-plain</plain:>` +
		`<C:x::>prefixed-double-colon</C:x::>` +
		`</D:prop>`)

	want := [][2]string{
		{"foo__svn_esc_c__bar", "u-prefix-lit"},
		{"foo:bar", "u-prefix-colon"},
		{"über__svn_esc_c__bar", "u-local-lit"},
		{"über:café", "u-local-colon"},
		{"svn:über__svn_esc_c__bar", "svn-u-lit"},
		{"svn:über:café", "svn-u-colon"},
		{"foo__svn_esc_c__bar", "default-ns-custom"},
		{"empty__svn_esc_c__self", ""},
		{"svn:foo__svn_esc_c__bar", "default-ns-svn"},
		{":foo__svn_esc_c__bar", "lead-colon-lit"},
		{":foo:bar", "lead-colon-multi"},
		{"x__svn_esc_c__:", "trail-colon-lit-c"},
		{"x__svn_esc_e__:", "trail-colon-lit-e"},
		{"x__svn_esc_c__:", ""},
		{":x__svn_esc_c__:", "both-colon-lit"},
		{"svn:x__svn_esc_c__:", "svn-trail-colon-lit"},
		{"plain:", "trail-colon-plain"},
		{"x::", "prefixed-double-colon"},
	}

	for _, mode := range []string{"direct", "one-byte"} {
		var dec *xml.Decoder
		if mode == "direct" {
			dec = PropertyDecoder(payload)
		} else {
			dec = xml.NewDecoder(iotest.OneByteReader(&colonEscapeReader{src: payload, maxOut: MaxPropertyDecoderOutputBytes}))
		}
		var parsed struct {
			Items []struct {
				XMLName xml.Name
				Text    string `xml:",chardata"`
			} `xml:",any"`
		}
		if err := dec.Decode(&parsed); err != nil {
			t.Fatalf("%s Unicode/default-ns Decode failed: %v", mode, err)
		}
		if len(parsed.Items) != len(want) {
			t.Fatalf("%s decoded %d items, want %d", mode, len(parsed.Items), len(want))
		}
		for i, item := range parsed.Items {
			gotName := PropertyName(item.XMLName)
			if gotName != want[i][0] || item.Text != want[i][1] {
				t.Fatalf("%s item[%d] = (%q, %q), want (%q, %q)", mode, i, gotName, item.Text, want[i][0], want[i][1])
			}
		}
	}
}

func TestColonEscapeReaderChunkSizesAndOutputCap(t *testing.T) {
	t.Parallel()
	payload := []byte(`<?xml version="1.0"?><!-- <C:c1:c2:c3>ignored</C:c1:c2:c3> -->` +
		`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/" xmlns:V="http://subversion.tigris.org/xmlns/dav/">` +
		`<C:org:team:owner V:encoding="base64">YWxpY2U=</C:org:team:owner>` +
		`<C:empty:multi:tag/>` +
		`<C:cdata:raw:test><![CDATA[<C:inside:cdata:tag>literal</C:inside:cdata:tag>]]></C:cdata:raw:test>` +
		`</D:prop>`)

	full, err := io.ReadAll(&colonEscapeReader{src: payload, maxOut: MaxPropertyDecoderOutputBytes})
	if err != nil {
		t.Fatalf("full ReadAll: %v", err)
	}
	for _, chunkSize := range []int{1, 2, 3, 5, 13, 14, 29} {
		var out bytes.Buffer
		r := &colonEscapeReader{src: payload, maxOut: MaxPropertyDecoderOutputBytes}
		buf := make([]byte, chunkSize)
		for {
			n, readErr := r.Read(buf)
			out.Write(buf[:n])
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				t.Fatalf("chunkSize=%d Read error: %v", chunkSize, readErr)
			}
		}
		if !bytes.Equal(out.Bytes(), full) {
			t.Fatalf("chunkSize=%d output mismatch:\ngot:  %s\nwant: %s", chunkSize, out.Bytes(), full)
		}
	}
	// Verify iotest.OneByteReader through xml.Decoder as well.
	oneByteDec := xml.NewDecoder(iotest.OneByteReader(&colonEscapeReader{src: payload, maxOut: MaxPropertyDecoderOutputBytes}))
	var parsed struct {
		Items []struct {
			XMLName xml.Name
			Text    string `xml:",chardata"`
		} `xml:",any"`
	}
	if err = oneByteDec.Decode(&parsed); err != nil {
		t.Fatalf("OneByteReader XML decode: %v", err)
	}
	if len(parsed.Items) != 3 ||
		PropertyName(parsed.Items[0].XMLName) != "org:team:owner" ||
		PropertyName(parsed.Items[1].XMLName) != "empty:multi:tag" ||
		PropertyName(parsed.Items[2].XMLName) != "cdata:raw:test" ||
		parsed.Items[2].Text != "<C:inside:cdata:tag>literal</C:inside:cdata:tag>" {
		t.Fatalf("unexpected decoded items: %+v", parsed.Items)
	}

	// Zero-length Read must be a safe no-op.
	if n, nilErr := (&colonEscapeReader{src: payload, maxOut: 64}).Read(nil); n != 0 || nilErr != nil {
		t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, nilErr)
	}

	// Tight maxOut cap rejects expansion immediately.
	capped := &colonEscapeReader{src: []byte(`<C:a:b:c:d:e:f>x</C:a:b:c:d:e:f>`), maxOut: 24}
	if _, capErr := io.ReadAll(capped); !errors.Is(capErr, ErrPropertyXMLTooLarge) {
		t.Fatalf("small maxOut error = %v, want ErrPropertyXMLTooLarge", capErr)
	}

	// 1) Per-tag raw (MaxPropertyTagRawBytes = 256 KiB) and expanded
	//    (MaxPropertyDecoderTagBytes = 2 MiB) caps: both a multiply-qualified
	//    tag (<256 KiB raw) that expands past 2 MiB and a raw single-colon tag
	//    exceeding 256 KiB must fail with ErrPropertyTagTooLarge before
	//    encoding/xml buffers the tag name.
	var overlongExpanded bytes.Buffer
	overlongExpanded.WriteString(`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><C:a`)
	overlongExpanded.Write(bytes.Repeat([]byte(":"), 170000)) // ~170 KiB raw < 256 KiB -> ~2.2 MiB expanded > 2 MiB
	overlongExpanded.WriteString(`/></D:prop>`)
	var sink struct{}
	if err = PropertyDecoder(overlongExpanded.Bytes()).Decode(&sink); !errors.Is(err, ErrPropertyTagTooLarge) {
		t.Fatalf("overlong expanded tag = %v, want ErrPropertyTagTooLarge", err)
	}

	rawOverlongTag := []byte(`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><C:` + strings.Repeat("a", MaxPropertyTagRawBytes+16) + `/></D:prop>`)
	if err = PropertyDecoder(rawOverlongTag).Decode(&sink); !errors.Is(err, ErrPropertyTagTooLarge) {
		t.Fatalf("overlong raw tag = %v, want ErrPropertyTagTooLarge", err)
	}

	// Leading-colon, digit-start, and trailing-colon literal-marker tags
	// exceeding raw/expanded limits must also be rejected before encoding/xml.
	for _, overlongPrefix := range []string{":", "1"} {
		overlongSpecial := []byte(`<D:prop xmlns:D="DAV:"><` + overlongPrefix + strings.Repeat("a", MaxPropertyTagRawBytes+16) + `/></D:prop>`)
		if err = PropertyDecoder(overlongSpecial).Decode(&sink); !errors.Is(err, ErrPropertyTagTooLarge) {
			t.Fatalf("overlong %q-start tag = %v, want ErrPropertyTagTooLarge", overlongPrefix, err)
		}
	}
	overlongTrailing := []byte(`<D:prop xmlns:D="DAV:"><__svn_esc` + strings.Repeat(":", 170000) + `: xmlns="http://subversion.tigris.org/xmlns/custom/"/></D:prop>`)
	if err = PropertyDecoder(overlongTrailing).Decode(&sink); !errors.Is(err, ErrPropertyTagTooLarge) {
		t.Fatalf("overlong trailing-colon literal-marker tag = %v, want ErrPropertyTagTooLarge", err)
	}

	// Quoted '>' / '<!--', nested '<!-- ... -->' comments with unclosed quotes
	// or '<'/'>' inside <!DOCTYPE ... [...]>, nested <!ENTITY ...> declarations,
	// and directives whose first byte after '!' is verbatim ('<!">', "<!'>",
	// '<!<>', '<!>>', '<!<!-- -->>') must all match encoding/xml's Directive
	// scanner without desynchronizing subsequent literal-marker or overlong tags.
	for _, directivePrefix := range []string{
		`<!DOCTYPE prop [<!-- ' --> <!-- " > < --> <!ENTITY x "> <!--"> <!ENTITY y '> <!--'>]>`,
		`<!">`,
		`<!'>`,
		`<!<>`,
		`<!>>`,
		`<!<!-- -->>`,
	} {
		directiveValid := []byte(directivePrefix + `<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><C:foo__svn_esc_c__bar>lit</C:foo__svn_esc_c__bar><C:foo:bar>col</C:foo:bar></D:prop>`)
		for _, mode := range []string{"direct", "one-byte"} {
			var dec *xml.Decoder
			if mode == "direct" {
				dec = PropertyDecoder(directiveValid)
			} else {
				dec = xml.NewDecoder(iotest.OneByteReader(&colonEscapeReader{src: directiveValid, maxOut: MaxPropertyDecoderOutputBytes}))
			}
			var directiveDoc struct {
				Items []struct {
					XMLName xml.Name
					Text    string `xml:",chardata"`
				} `xml:",any"`
			}
			if err = dec.Decode(&directiveDoc); err != nil || len(directiveDoc.Items) != 2 ||
				PropertyName(directiveDoc.Items[0].XMLName) != "foo__svn_esc_c__bar" ||
				PropertyName(directiveDoc.Items[1].XMLName) != "foo:bar" {
				t.Fatalf("%s directive %q decode err=%v items=%+v", mode, directivePrefix, err, directiveDoc.Items)
			}
		}
		directiveOverlong := []byte(directivePrefix + `<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><C:` + strings.Repeat("a", MaxPropertyTagRawBytes+16) + `/></D:prop>`)
		if err = PropertyDecoder(directiveOverlong).Decode(&sink); !errors.Is(err, ErrPropertyTagTooLarge) {
			t.Fatalf("overlong tag after directive %q = %v, want ErrPropertyTagTooLarge", directivePrefix, err)
		}
	}

	// 2) Cumulative stream cap (MaxPropertyDecoderOutputBytes = 64 MiB):
	//    many valid tags (each ~35 KiB expanded < 64 KiB per tag) whose combined
	//    expanded stream exceeds 64 MiB must abort with ErrPropertyXMLTooLarge.
	singleTag := `<C:a` + strings.Repeat(":a", 2500) + `/>` // ~35 KiB expanded (< 64 KiB tag cap)
	const tagCount = 2000                                   // 2000 * 35 KiB ≈ 70 MiB > 64 MiB stream cap
	var hostile bytes.Buffer
	hostile.Grow(len(singleTag)*tagCount + 128)
	hostile.WriteString(`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/">`)
	for range tagCount {
		hostile.WriteString(singleTag)
	}
	hostile.WriteString(`</D:prop>`)
	if err = PropertyDecoder(hostile.Bytes()).Decode(&sink); !errors.Is(err, ErrPropertyXMLTooLarge) {
		t.Fatalf("PropertyDecoder cumulative hostile expansion = %v, want ErrPropertyXMLTooLarge", err)
	}

	// Regression guard against O(N^2) rescanning on small Read buffers:
	// a 32 KiB colon-free local segment inside a multiply-qualified tag read
	// 1 byte at a time must complete in linear time and match full-buffer output.
	longSeg := strings.Repeat("x", 32<<10)
	longTagXML := []byte(`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><C:first:` + longSeg + `:last>ok</C:first:` + longSeg + `:last></D:prop>`)
	oneByteAll, err := io.ReadAll(iotest.OneByteReader(&colonEscapeReader{src: longTagXML, maxOut: MaxPropertyDecoderOutputBytes}))
	if err != nil {
		t.Fatalf("OneByteReader long local segment: %v", err)
	}
	var longDoc struct {
		Items []struct {
			XMLName xml.Name
			Text    string `xml:",chardata"`
		} `xml:",any"`
	}
	if unmarshalErr := xml.Unmarshal(oneByteAll, &longDoc); unmarshalErr != nil || len(longDoc.Items) != 1 || PropertyName(longDoc.Items[0].XMLName) != "first:"+longSeg+":last" || longDoc.Items[0].Text != "ok" {
		t.Fatalf("long local segment decode err=%v items=%d", unmarshalErr, len(longDoc.Items))
	}
}

func BenchmarkPropertyDecoderStandard(b *testing.B) {
	body := []byte(strings.Repeat(`<D:response xmlns:D="DAV:" xmlns:S="http://subversion.tigris.org/xmlns/svn/"><D:href>/repo/trunk/file.go</D:href><D:propstat><D:prop><S:eol-style>native</S:eol-style></D:prop></D:propstat></D:response>`, 8))
	b.ReportAllocs()
	for b.Loop() {
		_ = PropertyDecoder(body)
	}
}
