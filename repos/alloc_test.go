//go:build !race

package repos

import (
	"context"
	"strings"
	"testing"
)

func TestReposCoreZeroAllocs(t *testing.T) {
	propValue := []byte("2026-01-01T00:00:00.000000Z")
	mergeValue := []byte("/branches/feature-a:2-10,14*\n")
	longCleanPath := strings.Repeat("subpackage/", 12) + "handler.go"
	longDotDotPath := strings.Repeat("subpackage/", 12) + "../escape.go"
	singleToken := map[string]string{"/trunk/a b.txt": "opaquelocktoken:12345678-1234-1234-1234-1234567890ab"}
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"validate_custom_prop", func() { _ = ValidateWriteProp("custom:key", propValue) }},
		{"validate_svn_eol", func() { _ = ValidateWriteProp("svn:eol-style", []byte("native")) }},
		{"validate_node_mergeinfo", func() { _ = ValidateNodeWriteProp(ctx, "/trunk/file.go", "svn:mergeinfo", mergeValue) }},
		{"invalid_edit_path_clean", func() { _ = invalidEditPath("trunk/sub/file.go") }},
		{"invalid_edit_path_long_clean", func() { _ = invalidEditPath(longCleanPath) }},
		{"invalid_edit_path_long_dotdot", func() { _ = invalidEditPath(longDotDotPath) }},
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
