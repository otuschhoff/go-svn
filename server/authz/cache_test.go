package authz

import (
	"strings"
	"testing"
)

func TestFilteredCache(t *testing.T) {
	a, err := Parse(strings.NewReader("[/private]\nalice=r\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	first := a.tree("r", "alice")
	if a.tree("r", "bob") == first || a.tree("s", "alice") == first || a.tree("r", "alice") != first {
		t.Fatal("filtered tree not retained per repository and user")
	}
	for i := range maxFilteredTrees + 50 {
		a.tree("r", string(rune('a'+i)))
	}
	if len(a.filtered) > maxFilteredTrees {
		t.Fatal("unbounded filtered tree cache")
	}
}
