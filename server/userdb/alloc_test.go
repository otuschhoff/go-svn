//go:build !race

package userdb

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestUserdbZeroAllocs guards zero-allocation hot paths in bcryptCacheKey,
// encodeAPR1MD5, and cached HTTP Basic Auth verifications.
func TestUserdbZeroAllocs(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("s3cr3t"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	verify := HTPasswdFile("alice:" + string(hash) + "\n")
	if !verify("alice", "s3cr3t") {
		t.Fatal("warm-up verify failed")
	}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"bcryptCacheKey_stack", func() { _ = bcryptCacheKey("alice", "s3cr3t") }},
		{"htpasswd_cache_hit", func() { _ = verify("alice", "s3cr3t") }},
		{"encodeAPR1MD5", func() { _ = encodeAPR1MD5("apr-pass", "AbCdEf12") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
