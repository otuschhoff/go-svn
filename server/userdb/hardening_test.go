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
	var typedNilReader *strings.Reader
	if _, err := Parse(typedNilReader); !errors.Is(err, errInvalidPasswordDB) {
		t.Fatalf("Parse(typed-nil *strings.Reader) = %v, want errInvalidPasswordDB", err)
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

func TestHTPasswdModAuthnFileConformityAndHardening(t *testing.T) {
	t.Parallel()
	bcryptFirst, err := bcrypt.GenerateFromPassword([]byte("first-pw"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	bcryptSecond, err := bcrypt.GenerateFromPassword([]byte("second-pw"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	const shaFixture = "{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=" // "password"
	apr1 := encodeAPR1MD5("gecos-pw", "Salt1234")

	data := strings.Join([]string{
		"# Apache mod_authn_file top-down rules:",
		"dup:" + string(bcryptFirst) + ":First GECOS field",
		"dup:" + string(bcryptSecond),
		"disabled:!locked",
		"disabled:" + string(bcryptSecond),
		"nocolon",
		"nocolon:" + shaFixture,
		"emptyhash:",
		"emptyhash:" + shaFixture,
		"gecos-sha:" + shaFixture + ":Alice Smith:extra",
		"gecos-apr1:$apr1$Salt1234$" + string(apr1[:]) + ":APR1 Comment",
		"bad-apr1:$apr1$Salt1234$!!!!!!!!!!!!!!!!!!!!!!",
		"bad-apr1:" + shaFixture,
		"bad-bcrypt:$2y$99$invalidcostandlength",
		"bad\x00user:" + shaFixture,
		"bad\tuser:" + shaFixture,
		"bad\x7fuser:" + shaFixture,
	}, "\n") + "\n"

	verify := HTPasswdFile(data)
	if !verify("dup", "first-pw") {
		t.Fatal("first entry for duplicate user should authenticate")
	}
	if verify("dup", "second-pw") {
		t.Fatal("second duplicate entry must not override first entry")
	}
	if verify("disabled", "second-pw") {
		t.Fatal("later entry must not re-enable disabled leading entry")
	}
	if verify("nocolon", "password") {
		t.Fatal("later entry must not authenticate after leading username-only line without colon")
	}
	if verify("emptyhash", "password") {
		t.Fatal("later entry must not authenticate after leading empty-hash line")
	}
	if !verify("gecos-sha", "password") {
		t.Fatal("trailing :comment field broke {SHA} verification")
	}
	if !verify("gecos-apr1", "gecos-pw") {
		t.Fatal("trailing :comment field broke $apr1$ verification")
	}
	if verify("bad-bcrypt", "anything") {
		t.Fatal("malformed bcrypt hash unexpectedly accepted")
	}
	if verify("bad-apr1", "password") {
		t.Fatal("corrupt leading $apr1$ entry must not fall through to duplicate line")
	}
	if parsedEntries := parseHTPasswdEntries(data); len(parsedEntries) == 0 {
		t.Fatal("expected valid entries in parseHTPasswdEntries")
	} else if _, kept := parsedEntries["bad-apr1"]; kept {
		t.Fatal("parseHTPasswdEntries retained corrupt $apr1$ digest instead of rejecting it at parse time")
	}
	// Long (>64-byte) APR1 passwords exercise encodeAPR1MD5's heap fallback.
	longAPR1Pass := strings.Repeat("LongPass!", 10)
	longAPR1Hash := encodeAPR1MD5(longAPR1Pass, "Ab12Cd34")
	longVerify := HTPasswdFile("long:$apr1$Ab12Cd34$" + string(longAPR1Hash[:]) + "\n")
	if !longVerify("long", longAPR1Pass) || longVerify("long", longAPR1Pass+"x") {
		t.Fatal("APR1 verification failed for >64-byte password")
	}
	for _, ctrlUser := range []string{"bad\x00user", "bad\tuser", "bad\x7fuser"} {
		if verify(ctrlUser, "password") {
			t.Fatalf("control-char username %q unexpectedly accepted", ctrlUser)
		}
	}

	// SHAFile also honors first-entry-wins (including username-only lines) and trailing :comment fields.
	shaVerify := SHAFile("locked:*\nlocked:" + shaFixture + "\nnocolon\nnocolon:" + shaFixture + "\nok:" + shaFixture + ":comment\n")
	if shaVerify("locked", "password") {
		t.Fatal("SHAFile allowed second entry to bypass disabled leading entry")
	}
	if shaVerify("nocolon", "password") {
		t.Fatal("SHAFile allowed second entry to bypass leading username-only line without colon")
	}
	if !shaVerify("ok", "password") {
		t.Fatal("SHAFile rejected valid {SHA} entry with trailing :comment")
	}

	// VerifyCRAMResponse rejects oversized challenges and responses cleanly.
	db, err := Parse(strings.NewReader("[users]\ntim = tanstaaftanstaaf\n"))
	if err != nil {
		t.Fatal(err)
	}
	bigChallenge := "<" + strings.Repeat("1", maxCRAMChallengeBytes+1) + "@localhost>"
	if u, msg := db.VerifyCRAMResponse(bigChallenge, "tim "+strings.Repeat("a", cramDigestHexLen)); u != "" || msg != cramErrMalformed {
		t.Fatalf("oversized challenge = (%q, %q), want (\"\", %q)", u, msg, cramErrMalformed)
	}
	bigResp := strings.Repeat("u", maxCRAMResponseBytes) + " " + strings.Repeat("a", cramDigestHexLen)
	if u, msg := db.VerifyCRAMResponse("<1.2@localhost>", bigResp); u != "" || msg != cramErrMalformed {
		t.Fatalf("oversized response = (%q, %q), want (\"\", %q)", u, msg, cramErrMalformed)
	}
}
