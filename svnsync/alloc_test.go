//go:build !race

package svnsync

import "testing"

// TestSvnsyncZeroAllocs guards zero-allocation fast paths in normalize()
// (UTF-8 and pure-ASCII ISO-8859-* without CR) and trimR0Range() (no r0).
func TestSvnsyncZeroAllocs(t *testing.T) {
	opUTF8 := &operation{}
	opLatin1 := &operation{Mirror: Mirror{SourcePropEncoding: "ISO-8859-1"}}
	ascii := []byte("clean log message without carriage returns\n")

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"normalize_utf8_clean", func() { _, _ = opUTF8.normalize(ascii, nil) }},
		{"normalize_latin1_ascii", func() { _, _ = opLatin1.normalize(ascii, nil) }},
		{"trimR0Range_noop", func() { _, _ = trimR0Range("1-5,7,10-12*") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
