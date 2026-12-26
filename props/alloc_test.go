//go:build !race

package props

import "testing"

// TestPropsZeroAllocs guards zero-allocation hot paths in keyword translation
// and MIME/property-name predicates.
func TestPropsZeroAllocs(t *testing.T) {
	values := KeywordValues{"Rev": "42", "Author": "alice"}
	var buf [maxKeywordBytes + 2]byte
	candBasic := []byte("$Rev$")
	candContract := []byte("$Rev: 42 $")
	candFixedPad := []byte("$Rev::      $")
	candFixedTrunc := []byte("$Author::    $")

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"translateKeywordInto_expand", func() { _, _ = translateKeywordInto(buf[:0], candBasic, values, true) }},
		{"translateKeywordInto_contract", func() { _, _ = translateKeywordInto(buf[:0], candContract, values, false) }},
		{"translateKeywordInto_fixed_pad", func() { _, _ = translateKeywordInto(buf[:0], candFixedPad, values, true) }},
		{"translateKeywordInto_fixed_trunc", func() { _, _ = translateKeywordInto(buf[:0], candFixedTrunc, values, true) }},
		{"IsBinaryMIMEType_text", func() { _ = IsBinaryMIMEType("text/plain") }},
		{"IsBinaryMIMEType_bin", func() { _ = IsBinaryMIMEType("application/octet-stream") }},
		{"ValidPropertyName", func() { _ = ValidPropertyName("svn:mergeinfo") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
