//go:build !race

package repos

import "testing"

func TestReposCoreZeroAllocs(t *testing.T) {
	propValue := []byte("2026-01-01T00:00:00.000000Z")
	singleToken := map[string]string{"/trunk/a b.txt": "opaquelocktoken:12345678-1234-1234-1234-1234567890ab"}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"validate_custom_prop", func() { _ = ValidateWriteProp("custom:key", propValue) }},
		{"validate_svn_eol", func() { _ = ValidateWriteProp("svn:eol-style", []byte("native")) }},
		{"invalid_edit_path_clean", func() { _ = invalidEditPath("trunk/sub/file.go") }},
		{"validate_lock_token", func() { _ = validateLockToken("opaquelocktoken:1234") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.1f objects/op, want 0", tc.name, allocs)
			}
		})
	}

	// lockTokenContent with a single entry allocates only the returned []byte slice,
	// even when the path contains many URI-escaped characters.
	for _, tc := range []struct {
		name   string
		tokens map[string]string
	}{
		{"single_space", singleToken},
		{"multi_escapes", map[string]string{"/trunk/a b c d e|<>\"\\^`{}.txt": "opaquelocktoken:12345678-1234-1234-1234-1234567890ab"}},
	} {
		t.Run("lockTokenContent_"+tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, func() {
				_ = lockTokenContent(tc.tokens)
			}); allocs != 1 {
				t.Fatalf("lockTokenContent(%s) allocated %.1f objects/op, want 1", tc.name, allocs)
			}
		})
	}
}
