package userdb

import (
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

type htpasswdEntry struct {
	bcryptHash []byte
	sha1Sum    []byte
}

// HTPasswdFile parses htpasswd entries supporting bcrypt ($2y$, $2a$, $2b$)
// and legacy {SHA} hashes, returning a Basic authentication verifier.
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
		if len(entry.bcryptHash) != 0 {
			return bcrypt.CompareHashAndPassword(entry.bcryptHash, []byte(password)) == nil
		}
		sum := sha1.Sum([]byte(password))
		return subtle.ConstantTimeCompare(sum[:], entry.sha1Sum) == 1
	}
}

func parseHTPasswdHash(value string) (htpasswdEntry, bool) {
	if strings.HasPrefix(value, "$2a$") || strings.HasPrefix(value, "$2b$") || strings.HasPrefix(value, "$2y$") {
		return htpasswdEntry{bcryptHash: []byte(value)}, true
	}
	sum, ok := parseSHAHash(value)
	if !ok {
		return htpasswdEntry{}, false
	}
	return htpasswdEntry{sha1Sum: sum}, true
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
