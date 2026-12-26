package userdb

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestParseAndLoadHardening(t *testing.T) {
	t.Parallel()
	if _, err := Parse(nil); !errors.Is(err, errInvalidPasswordDB) {
		t.Fatalf("Parse(nil) = %v, want errInvalidPasswordDB", err)
	}
	// Load rejects directories (non-regular files).
	if _, err := Load(t.TempDir()); !errors.Is(err, errPasswordNotRegular) {
		t.Fatalf("Load(dir) = %v, want errPasswordNotRegular", err)
	}
	// Load rejects oversized files (> maxPasswordDBBytes).
	big := filepath.Join(t.TempDir(), "huge-passwd")
	f, err := os.Create(big) //nolint:gosec // temp file inside t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(maxPasswordDBBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(big); !errors.Is(err, errPasswordTooLarge) {
		t.Fatalf("Load(oversized) = %v, want errPasswordTooLarge", err)
	}
	// Parse rejects oversized streams instead of truncating a line straddling maxPasswordDBBytes.
	header := "[users]\n# "
	entry := "\nalice = secret\n"
	padLen := maxPasswordDBBytes - len(header) - len("\nalice =")
	oversized := header + strings.Repeat("x", padLen) + entry
	if _, err = Parse(strings.NewReader(oversized)); !errors.Is(err, errPasswordTooLarge) {
		t.Fatalf("Parse(oversized) = %v, want errPasswordTooLarge", err)
	}
}

func TestChallengeHostnameValidation(t *testing.T) {
	t.Parallel()
	// Empty hostname falls back to "localhost".
	ch, err := Challenge("")
	if err != nil || !strings.HasSuffix(ch, "@localhost>") {
		t.Fatalf("Challenge(\"\") = (%q, %v), want @localhost>", ch, err)
	}
	for _, bad := range []string{
		"bad\r\nhost",
		"bad>host",
		"bad<host",
		"bad host",
		"bad\x00host",
		"bad\x7fhost",
		"host\u00a0name",
		"host\u0085name",
		"höst.example",
	} {
		if _, err := Challenge(bad); !errors.Is(err, errInvalidChallengeHost) {
			t.Errorf("Challenge(%q) = %v, want errInvalidChallengeHost", bad, err)
		}
	}
}

func TestBcryptCacheKeyFastPathAndCollisionResistance(t *testing.T) {
	t.Parallel()
	// Length-prefixed encoding prevents boundary collisions.
	if bcryptCacheKey("ab", "c") == bcryptCacheKey("a", "bc") {
		t.Fatal("bcryptCacheKey collided across username/password boundary")
	}
	// Both stack fast-path (<=128 bytes) and heap fallback (>128 bytes) must be deterministic.
	longUser := strings.Repeat("u", 80)
	longPass := strings.Repeat("p", 80)
	k1 := bcryptCacheKey(longUser, longPass)
	k2 := bcryptCacheKey(longUser, longPass)
	if k1 != k2 {
		t.Fatal("bcryptCacheKey not deterministic on heap fallback")
	}
	if k1 == bcryptCacheKey(longUser, longPass+"!") {
		t.Fatal("bcryptCacheKey ignored trailing byte on heap fallback")
	}
}

func TestHTPasswdConcurrentBcryptAndAPR1(t *testing.T) {
	t.Parallel()
	bcryptHash, err := bcrypt.GenerateFromPassword([]byte("s3cr3t"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	apr1 := encodeAPR1MD5("apr-pass", "AbCdEf12")
	data := "alice:" + string(bcryptHash) + "\nbob:$apr1$AbCdEf12$" + string(apr1[:]) + "\n"
	verify := HTPasswdFile(data)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				if !verify("alice", "s3cr3t") {
					t.Error("alice valid bcrypt rejected")
					return
				}
				if verify("alice", "wrong") {
					t.Error("alice wrong bcrypt accepted")
					return
				}
				if !verify("bob", "apr-pass") {
					t.Error("bob valid apr1 rejected")
					return
				}
				if verify("bob", "wrong") {
					t.Error("bob wrong apr1 accepted")
					return
				}
			}
		})
	}
	wg.Wait()
}
