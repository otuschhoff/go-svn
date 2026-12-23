package apr

import "testing"

func TestMatchClasses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"[a-c]x", "bx", true},
		{"[!a-c]", "b", false},
		{"[^a-c]", "d", true},
		{"[]a]", "]", true},
		{"[a-]", "-", true},
		{`[\]-a]`, "^", true},
		{`[a-\c]`, "b", true},
		{"[a", "[a", true},
		{`[a\`, `[a\`, true},
		{`[a-\`, `[a-\`, true},
		{`\*`, "*", true},
		{`\*`, "a", false},
	} {
		if got := Match(tc.pattern, tc.name); got != tc.want {
			t.Errorf("Match(%q, %q) = %t, want %t", tc.pattern, tc.name, got, tc.want)
		}
	}
}
