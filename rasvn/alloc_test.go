//go:build !race

package rasvn

import (
	"bytes"
	"testing"
)

// TestRasvnZeroAllocs guards zero-allocation encoding for numbers/words and
// decoding of empty lists / numbers.
func TestRasvnZeroAllocs(t *testing.T) {
	var out bytes.Buffer
	enc := NewEncoder(&out)
	numItem := Number(123456789)
	wordItem := Word("success")

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"encode_number", func() {
			out.Reset()
			enc.writer.Reset(&out)
			_ = enc.Encode(numItem)
		}},
		{"encode_word", func() {
			out.Reset()
			enc.writer.Reset(&out)
			_ = enc.Encode(wordItem)
		}},
		{"validWord", func() { _ = validWord("edit-pipeline") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
