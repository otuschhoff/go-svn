package userdb

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

const (
	apr1Prefix   = "$apr1$"
	apr1Rounds   = 1000
	apr1HashLen  = 22
	apr1MaxSalt  = 8
	apr1Alphabet = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

type htpasswdEntry struct {
	bcryptHash []byte
	apr1Salt   string
	apr1Hash   []byte
	sha1Sum    []byte
}

// HTPasswdFile parses htpasswd entries supporting bcrypt ($2y$, $2a$, $2b$),
// Apache APR1-MD5 ($apr1$), and legacy {SHA} hashes, returning a Basic
// authentication verifier.
func HTPasswdFile(data string) func(string, string) bool {
	users := map[string]htpasswdEntry{}
	for line := range strings.Lines(data) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		name, value, ok := strings.Cut(trimmed, ":")
		if !ok || name == "" {
			continue
		}
		if entry, valid := parseHTPasswdHash(value); valid {
			users[name] = entry
		}
	}
	return func(name, password string) bool {
		entry, ok := users[name]
		if !ok {
			return false
		}
		switch {
		case len(entry.bcryptHash) != 0:
			return bcrypt.CompareHashAndPassword(entry.bcryptHash, []byte(password)) == nil
		case len(entry.apr1Hash) != 0:
			got := encodeAPR1MD5(password, entry.apr1Salt)
			return subtle.ConstantTimeCompare(got[:], entry.apr1Hash) == 1
		default:
			sum := sha1.Sum([]byte(password))
			return subtle.ConstantTimeCompare(sum[:], entry.sha1Sum) == 1
		}
	}
}

func parseHTPasswdHash(value string) (htpasswdEntry, bool) {
	if strings.HasPrefix(value, "$2a$") || strings.HasPrefix(value, "$2b$") || strings.HasPrefix(value, "$2y$") {
		return htpasswdEntry{bcryptHash: []byte(value)}, true
	}
	if rest, ok := strings.CutPrefix(value, apr1Prefix); ok {
		salt, hash, found := strings.Cut(rest, "$")
		if !found || len(salt) == 0 || len(salt) > apr1MaxSalt || len(hash) != apr1HashLen {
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

func encodeAPR1MD5(password, salt string) [apr1HashLen]byte {
	pwBytes := []byte(password)
	saltBytes := []byte(salt)

	alt := md5.New()
	_, _ = alt.Write(pwBytes)
	_, _ = alt.Write(saltBytes)
	_, _ = alt.Write(pwBytes)
	altSum := alt.Sum(nil)

	ctx := md5.New()
	_, _ = ctx.Write(pwBytes)
	_, _ = ctx.Write([]byte(apr1Prefix))
	_, _ = ctx.Write(saltBytes)
	for n := len(pwBytes); n > 0; n -= md5.Size {
		_, _ = ctx.Write(altSum[:min(md5.Size, n)])
	}
	for n := len(pwBytes); n > 0; n >>= 1 {
		if n&1 != 0 {
			_, _ = ctx.Write([]byte{0})
		} else {
			_, _ = ctx.Write(pwBytes[:1])
		}
	}
	final := apr1Stretch(ctx.Sum(nil), pwBytes, saltBytes)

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
		dst[i] = apr1Alphabet[v&0x3f]
		v >>= 6
	}
}

func parseSHAHash(value string) ([]byte, bool) {
	encoded, ok := strings.CutPrefix(value, "{SHA}")
	if !ok {
		return nil, false
	}
	sum, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(sum) != sha1.Size {
		return nil, false
	}
	return sum, true
}

// SHAFile parses htpasswd {SHA} entries and returns a Basic password verifier.
// These unsalted hashes are intended only for compatibility with test fixtures.
func SHAFile(data string) func(string, string) bool {
	users := map[string][]byte{}
	for line := range strings.Lines(data) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		name, value, ok := strings.Cut(trimmed, ":")
		if !ok || name == "" {
			continue
		}
		if sum, valid := parseSHAHash(value); valid {
			users[name] = sum
		}
	}
	return func(name, password string) bool {
		want, ok := users[name]
		if !ok {
			return false
		}
		sum := sha1.Sum([]byte(password))
		return subtle.ConstantTimeCompare(sum[:], want) == 1
	}
}
