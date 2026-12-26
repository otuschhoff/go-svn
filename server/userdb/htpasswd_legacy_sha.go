package userdb

import (
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"strings"
)

const shaPrefix = "{SHA}"

// verifyLegacySHA1 verifies a password against a legacy Apache htpasswd {SHA}
// digest in constant time. Isolated in this slow-churn file so routine edits to
// htpasswd.go do not shift the line number of the legacy SHA-1 compatibility check.
func verifyLegacySHA1(password string, want []byte) bool {
	sum := sha1.Sum([]byte(password))
	return subtle.ConstantTimeCompare(sum[:], want) == 1
}

func parseSHAHash(value string) ([]byte, bool) {
	encoded, ok := strings.CutPrefix(value, shaPrefix)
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
	forEachHTPasswdLine(data, func(name, value string) {
		if sum, valid := parseSHAHash(value); valid {
			users[name] = sum
		}
	})
	return func(name, password string) bool {
		if len(password) > maxHTPasswdPasswordBytes {
			return false
		}
		want, ok := users[name]
		if !ok {
			return false
		}
		return verifyLegacySHA1(password, want)
	}
}
