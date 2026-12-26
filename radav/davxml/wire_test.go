package davxml

import (
	"encoding/xml"
	"strings"
	"testing"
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
	// 22 colons in custom property name (exceeds legacy 16-pass regexp limit),
	// plus CDATA and XML comments containing literal multiply-qualified tags.
	deepName := "a:b:c:d:e:f:g:h:i:j:k:l:m:n:o:p:q:r:s:t:u:v:w"
	payload := `<?xml version="1.0"?><!-- <C:x:y:z>comment</C:x:y:z> -->` +
		`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/">` +
		`<C:` + deepName + `><![CDATA[<C:raw:tag:here>keep</C:raw:tag:here>]]></C:` + deepName + `>` +
		`</D:prop>`

	var doc struct {
		Items []struct {
			XMLName xml.Name
			Text    string `xml:",chardata"`
		} `xml:",any"`
	}
	if err := PropertyDecoder([]byte(payload)).Decode(&doc); err != nil {
		t.Fatalf("Decode deep custom property: %v", err)
	}
	if len(doc.Items) != 1 {
		t.Fatalf("got %d items, want 1", len(doc.Items))
	}
	if got := PropertyName(doc.Items[0].XMLName); got != deepName {
		t.Fatalf("PropertyName = %q, want %q", got, deepName)
	}
	if want := "<C:raw:tag:here>keep</C:raw:tag:here>"; doc.Items[0].Text != want {
		t.Fatalf("CDATA text = %q, want %q", doc.Items[0].Text, want)
	}

	// Truncated / malformed XML fragments must never panic in PropertyDecoder.
	for _, frag := range []string{"", "<", "</", "<!", "<!--", "<![CDATA[", "<?", "<1:2:3>", "<<C:a:b:c>"} {
		_ = PropertyDecoder([]byte(frag))
	}
}

func BenchmarkPropertyDecoderStandard(b *testing.B) {
	body := []byte(strings.Repeat(`<D:response xmlns:D="DAV:" xmlns:S="http://subversion.tigris.org/xmlns/svn/"><D:href>/repo/trunk/file.go</D:href><D:propstat><D:prop><S:eol-style>native</S:eol-style></D:prop></D:propstat></D:response>`, 8))
	b.ReportAllocs()
	for b.Loop() {
		_ = PropertyDecoder(body)
	}
}
