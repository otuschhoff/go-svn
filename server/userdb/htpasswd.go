package userdb

import (
	"crypto/md5"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/otuschhoff/go-svn/internal/flightlru"
)

const (
	bcryptPrefix2a           = "$2a$"
	bcryptPrefix2b           = "$2b$"
	bcryptPrefix2y           = "$2y$"
	apr1Prefix               = "$apr1$"
	apr1Rounds               = 1000
	apr1HashLen              = 22
	apr1MaxSalt              = 8
	apr1Mask6Bit             = 0x3f
	apr1Shift6Bit            = 6
	apr1Alphabet             = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	authCacheBudget          = 1024
	cacheKeyLenBytes         = 8
	cacheKeyStackBuf         = 128
	apr1PasswordStackBuf     = 64
	maxHTPasswdPasswordBytes = 4096
)

//nolint:gochecknoglobals // immutable APR1 base64-64 alphabet membership table
var apr1ValidTable = buildAPR1ValidTable()

func buildAPR1ValidTable() [256]bool {
	var t [256]bool
	for i := range len(apr1Alphabet) {
		t[apr1Alphabet[i]] = true
	}
	return t
}

func isValidAPR1Hash(hash string) bool {
	if len(hash) != apr1HashLen {
		return false
	}
	for i := range len(hash) {
		if !apr1ValidTable[hash[i]] {
			return false
		}
	}
	return true
}

type htpasswdEntry struct {
	bcryptHash []byte
	apr1Salt   string
	apr1Hash   []byte
	sha1Sum    []byte
}

// forEachHTPasswdLine visits the first occurrence of each valid username in an
// Apache htpasswd payload, matching mod_authn_file.c:authn_file_check_password:
// blank/comment lines are skipped, optional trailing ":comment" fields after
// the hash are ignored via ap_getword(&rpw, ':'), and duplicate lines for an
// already-seen user are ignored — including leading username-only lines without
// a colon — so a disabled or malformed leading entry ("user" or "user:!") cannot
// be bypassed by a stale entry lower in the file.
func forEachHTPasswdLine(data string, visit func(name, value string)) {
	var seen map[string]struct{}
	for line := range strings.Lines(data) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		name, rest, ok := strings.Cut(trimmed, ":")
		if !isValidHTPasswdUsername(name) {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		seen[name] = struct{}{}
		if !ok {
			// mod_authn_file.c:87-96 stops at the first matching username even
			// without a colon; keep the user recorded in seen without visiting.
			continue
		}
		hashField, _, _ := strings.Cut(rest, ":")
		visit(name, hashField)
	}
}

func isValidHTPasswdUsername(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		if name[i] < ' ' || name[i] == asciiDEL {
			return false
		}
	}
	return true
}

func parseHTPasswdEntries(data string) map[string]htpasswdEntry {
	users := map[string]htpasswdEntry{}
	forEachHTPasswdLine(data, func(name, value string) {
		if entry, valid := parseHTPasswdHash(value); valid {
			users[name] = entry
		}
	})
	return users
}

// HTPasswdFile parses htpasswd entries supporting bcrypt ($2y$, $2a$, $2b$),
// Apache APR1-MD5 ($apr1$), and legacy {SHA} hashes, returning a Basic
// authentication verifier.
func HTPasswdFile(data string) func(string, string) bool {
	users := parseHTPasswdEntries(data)
	// authCache coalesces concurrent Basic Auth checks (e.g. parallel HTTPv2
	// PROPFIND/GET/PUT requests) for stretched hashes (bcrypt and $apr1$) and
	// caches only positive verifications (cost=1; failed checks return cost=0 so
	// invalid passwords are never cached, cannot evict valid entries, and always
	// pay full stretch cost). Scoping the cache to this closure ensures htpasswd
	// file reloads automatically drop old entries.
	var authCache flightlru.Shard[[sha256.Size]byte, bool]
	return func(name, password string) bool {
		if len(password) > maxHTPasswdPasswordBytes {
			return false
		}
		entry, ok := users[name]
		if !ok {
			return false
		}
		switch {
		case len(entry.bcryptHash) != 0:
			valid, _ := authCache.Do(bcryptCacheKey(name, password), authCacheBudget, func() (bool, int, error) {
				matched := bcrypt.CompareHashAndPassword(entry.bcryptHash, []byte(password)) == nil
				if !matched {
					return false, 0, nil
				}
				return true, 1, nil
			})
			return valid
		case len(entry.apr1Hash) != 0:
			valid, _ := authCache.Do(bcryptCacheKey(name, password), authCacheBudget, func() (bool, int, error) {
				got := encodeAPR1MD5(password, entry.apr1Salt)
				if subtle.ConstantTimeCompare(got[:], entry.apr1Hash) != 1 {
					return false, 0, nil
				}
				return true, 1, nil
			})
			return valid
		default:
			return verifyLegacySHA1(password, entry.sha1Sum)
		}
	}
}

// bcryptCacheKey computes SHA-256(uint64le(len(name)) || name || password)
// without heap allocations for typical credentials (<= 120 combined bytes).
func bcryptCacheKey(name, password string) [sha256.Size]byte {
	if total := cacheKeyLenBytes + len(name) + len(password); total <= cacheKeyStackBuf {
		var buf [cacheKeyStackBuf]byte
		binary.LittleEndian.PutUint64(buf[:cacheKeyLenBytes], uint64(len(name)))
		n := cacheKeyLenBytes + copy(buf[cacheKeyLenBytes:], name)
		n += copy(buf[n:], password)
		return sha256.Sum256(buf[:n])
	}
	h := sha256.New()
	var lenBuf [cacheKeyLenBytes]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(name)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(name))
	_, _ = h.Write([]byte(password))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

func parseHTPasswdHash(value string) (htpasswdEntry, bool) {
	if strings.HasPrefix(value, bcryptPrefix2a) || strings.HasPrefix(value, bcryptPrefix2b) || strings.HasPrefix(value, bcryptPrefix2y) {
		hash := []byte(value)
		if _, err := bcrypt.Cost(hash); err != nil {
			return htpasswdEntry{}, false
		}
		return htpasswdEntry{bcryptHash: hash}, true
	}
	if rest, ok := strings.CutPrefix(value, apr1Prefix); ok {
		salt, hash, found := strings.Cut(rest, "$")
		if !found || len(salt) == 0 || len(salt) > apr1MaxSalt || !isValidAPR1Hash(hash) {
			return htpasswdEntry{}, false
		}
		return htpasswdEntry{apr1Salt: salt, apr1Hash: []byte(hash)}, true
	}
	sum, ok := parseSHAHash(value)
	if !ok {
		return htpasswdEntry{}, false
	}
	return htpasswdEntry{sha1Sum: sum}, true
}

var (
	apr1PrefixBytes = []byte(apr1Prefix) //nolint:gochecknoglobals // immutable APR1-MD5 prefix
	apr1ZeroByte    = []byte{0}          //nolint:gochecknoglobals // immutable zero byte for APR1-MD5
)

func encodeAPR1MD5(password, salt string) [apr1HashLen]byte {
	var pwStack [apr1PasswordStackBuf]byte
	var pwBytes []byte
	if len(password) <= len(pwStack) {
		pwBytes = pwStack[:copy(pwStack[:], password)]
	} else {
		pwBytes = []byte(password)
	}
	var saltStack [apr1MaxSalt]byte
	saltBytes := saltStack[:copy(saltStack[:], salt)]

	alt := md5.New()
	_, _ = alt.Write(pwBytes)
	_, _ = alt.Write(saltBytes)
	_, _ = alt.Write(pwBytes)
	var altBuf [md5.Size]byte
	altSum := alt.Sum(altBuf[:0])

	ctx := md5.New()
	_, _ = ctx.Write(pwBytes)
	_, _ = ctx.Write(apr1PrefixBytes)
	_, _ = ctx.Write(saltBytes)
	for n := len(pwBytes); n > 0; n -= md5.Size {
		_, _ = ctx.Write(altSum[:min(md5.Size, n)])
	}
	for n := len(pwBytes); n > 0; n >>= 1 {
		if n&1 != 0 {
			_, _ = ctx.Write(apr1ZeroByte)
		} else {
			_, _ = ctx.Write(pwBytes[:1])
		}
	}
	var finalBuf [md5.Size]byte
	final := apr1Stretch(ctx.Sum(finalBuf[:0]), pwBytes, saltBytes)

	var out [apr1HashLen]byte
	writeAPR1Group(out[0:4], uint32(final[0])<<16|uint32(final[6])<<8|uint32(final[12]))
	writeAPR1Group(out[4:8], uint32(final[1])<<16|uint32(final[7])<<8|uint32(final[13]))
	writeAPR1Group(out[8:12], uint32(final[2])<<16|uint32(final[8])<<8|uint32(final[14]))
	writeAPR1Group(out[12:16], uint32(final[3])<<16|uint32(final[9])<<8|uint32(final[15]))
	writeAPR1Group(out[16:20], uint32(final[4])<<16|uint32(final[10])<<8|uint32(final[5]))
	writeAPR1Group(out[20:22], uint32(final[11]))
	return out
}

func apr1Stretch(final, pwBytes, saltBytes []byte) []byte {
	// Keep md5.New() local so the compiler devirtualizes and stack-allocates the digest.
	round := md5.New()
	for i := range apr1Rounds {
		round.Reset()
		if i&1 != 0 {
			_, _ = round.Write(pwBytes)
		} else {
			_, _ = round.Write(final)
		}
		if i%3 != 0 {
			_, _ = round.Write(saltBytes)
		}
		if i%7 != 0 {
			_, _ = round.Write(pwBytes)
		}
		if i&1 != 0 {
			_, _ = round.Write(final)
		} else {
			_, _ = round.Write(pwBytes)
		}
		final = round.Sum(final[:0])
	}
	return final
}

func writeAPR1Group(dst []byte, v uint32) {
	for i := range dst {
		dst[i] = apr1Alphabet[v&apr1Mask6Bit]
		v >>= apr1Shift6Bit
	}
}
