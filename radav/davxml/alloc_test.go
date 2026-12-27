//go:build !race

package davxml

import (
	"encoding/xml"
	"testing"
)

func TestWireZeroAllocs(t *testing.T) {
	standardBody := []byte(`<?xml version="1.0"?><D:prop xmlns:D="DAV:" xmlns:S="http://subversion.tigris.org/xmlns/svn/"><!-- <C:a:b:c/> --><S:log><![CDATA[<C:a:b:c>literal</C:a:b:c>]]></S:log></D:prop>`)
	if allocs := testing.AllocsPerRun(100, func() {
		if hasTagNeedingEscape(standardBody) {
			t.Fatal("unexpected tag escape match")
		}
	}); allocs != 0 {
		t.Fatalf("hasTagNeedingEscape allocated %.1f objects, want 0", allocs)
	}

	customSingleColon := xml.Name{Space: Custom, Local: "org:owner"}
	if allocs := testing.AllocsPerRun(100, func() {
		if got := PropertyName(customSingleColon); got != "org:owner" {
			t.Fatalf("PropertyName = %q", got)
		}
	}); allocs != 0 {
		t.Fatalf("PropertyName custom without escape allocated %.1f objects, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if !ValidPropertyTag("org:team:owner") || !ValidPropertyTag("foo::1bar") || ValidPropertyTag("1bad") {
			t.Fatal("unexpected ValidPropertyTag result")
		}
	}); allocs != 0 {
		t.Fatalf("ValidPropertyTag ASCII allocated %.1f objects, want 0", allocs)
	}
}
