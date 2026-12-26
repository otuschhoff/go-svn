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

	// End-to-end PropertyDecoder cap: ~10.5 MiB input of ":a" segments would
	// expand past MaxPropertyDecoderOutputBytes (64 MiB) by 7x; PropertyDecoder
	// must abort with ErrPropertyXMLTooLarge without allocating an 80 MiB buffer.
	var hostile bytes.Buffer
	hostile.Grow((11 << 20) + 64)
	hostile.WriteString(`<D:prop xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><C:a`)
	const repeats = 5_200_000 // 5.2M * 14 bytes ("__svn_colon__a") > 64 MiB
	chunk := bytes.Repeat([]byte(":a"), 4096)
	for rem := repeats; rem > 0; {
		step := min(rem, 4096)
		hostile.Write(chunk[:step*2])
		rem -= step
	}
	hostile.WriteString(`/></D:prop>`)
	var sink struct{}
	if err = PropertyDecoder(hostile.Bytes()).Decode(&sink); !errors.Is(err, ErrPropertyXMLTooLarge) {
		t.Fatalf("PropertyDecoder hostile expansion = %v, want ErrPropertyXMLTooLarge", err)
	}

	// Regression guard against O(N^2) rescanning on small Read buffers:
	// a 128 KiB colon-free local segment inside a multiply-qualified tag read
	// 1 byte at a time must complete in linear time and match full-buffer output.
	longSeg := strings.Repeat("x", 128<<10)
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
