package rasvn

import (
	"math"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestDirectorySizeSentinel(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		size  uint64
		valid bool
	}{
		{"dir", math.MaxUint64, true},
		{"file", math.MaxUint64, false},
		{"dir", 1 << 63, false},
	} {
		entry, err := parseDirent([]Item{Word(tc.kind), Number(tc.size), Word("false"), Number(1)}, "node")
		if (err == nil) != tc.valid || tc.valid && entry.Size != -1 {
			t.Errorf("stat %s size %d: entry=%+v err=%v", tc.kind, tc.size, entry, err)
		}
		_, entry, err = parseListDirent(List(String([]byte("node")), Word(tc.kind), List(Number(tc.size))), svn.DirentSize)
		if (err == nil) != tc.valid || tc.valid && entry.Size != -1 {
			t.Errorf("list %s size %d: entry=%+v err=%v", tc.kind, tc.size, entry, err)
		}
	}
}
