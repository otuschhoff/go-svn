//go:build !race

package config

import "testing"

// TestConfigZeroAllocs guards zero-allocation lookups for canonical lowercase
// section/option queries without interpolation.
func TestConfigZeroAllocs(t *testing.T) {
	cfg := New()
	doc := cfg.File("config")

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"Document_Lookup", func() { _, _ = doc.Lookup("auth", "store-passwords") }},
		{"Config_Get", func() { _ = cfg.Get("auth", "store-passwords", "") }},
		{"ParseBool", func() { _, _ = ParseBool("yes", false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
