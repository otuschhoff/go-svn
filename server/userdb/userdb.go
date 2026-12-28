package userdb

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/config"
)

const (
	challengeNonceBytes   = 8
	cramDigestHexLen      = 2 * md5.Size
	maxPasswordDBBytes    = 16 << 20
	maxCRAMChallengeBytes = 4096
	maxCRAMResponseBytes  = 4096
	asciiDEL              = 0x7f
	defaultChallengeHost  = "localhost"
	cramUsersSection      = "users"
	cramErrMalformed      = "Malformed client response in authentication"
	cramErrUserNotFound   = "Username not found"
	cramErrBadPassword    = "Password incorrect"
)

var (
	errInvalidPasswordDB    = errors.New("cannot read svnserve password database")
	errPasswordNotRegular   = errors.New("svnserve password database is not a regular file")
	errPasswordTooLarge     = errors.New("svnserve password database exceeds maximum size")
	errInvalidChallengeHost = errors.New("invalid CRAM-MD5 challenge hostname")
)

// DB is an immutable svnserve password database.
type DB struct {
	doc *config.Document
}

func isNilPasswordReader(r io.Reader) bool {
	if r == nil {
		return true
	}
	switch rv := reflect.ValueOf(r); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can wrap a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// Parse reads an svnserve password database.
func Parse(r io.Reader) (*DB, error) {
	if isNilPasswordReader(r) {
		return nil, errInvalidPasswordDB
	}
	doc, err := config.Parse(r)
	if err != nil {
		if errors.Is(err, config.ErrConfigTooLarge) {
			return nil, errPasswordTooLarge
		}
		// Config syntax errors can quote the entire password line.
		return nil, errInvalidPasswordDB
	}
	return &DB{doc: doc}, nil
}

// Load reads a password database from path, enforcing regular-file and size limits.
func Load(path string) (*DB, error) {
	file, err := os.Open(path) //nolint:gosec // The administrator configures the database path.
	if err != nil {
		return nil, err //nolint:wrapcheck // Callers may test the *os.PathError, which already names the path.
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err //nolint:wrapcheck // Callers may test the *os.PathError.
	}
	if !info.Mode().IsRegular() {
		return nil, errPasswordNotRegular
	}
	if info.Size() > maxPasswordDBBytes {
		return nil, errPasswordTooLarge
	}
	return Parse(io.LimitReader(file, maxPasswordDBBytes+1))
}

// Challenge returns a fresh CRAM-MD5 challenge for hostname. An empty hostname
// defaults to "localhost"; non-ASCII bytes, control characters, whitespace, and
// angle brackets are rejected to prevent malformed RFC 2195 challenge headers.
//
// Ported from subversion/libsvn_ra_svn/cram.c (1.15.0): make_nonce, svn_ra_svn_cram_server
func Challenge(hostname string) (string, error) {
	if hostname == "" {
		hostname = defaultChallengeHost
	}
	for i := range len(hostname) {
		ch := hostname[i]
		if ch <= ' ' || ch >= asciiDEL || ch == '<' || ch == '>' {
			return "", errInvalidChallengeHost
		}
	}
	var nonce [challengeNonceBytes]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("generate challenge: %w", err)
	}
	const challengeOverhead = 44 // '<' + max uint64 (20) + '.' + max int64 (19) + '@' + '>'
	out := make([]byte, 0, challengeOverhead+len(hostname))
	out = append(out, '<')
	out = strconv.AppendUint(out, binary.BigEndian.Uint64(nonce[:]), 10)
	out = append(out, '.')
	out = strconv.AppendInt(out, time.Now().UnixMicro(), 10)
	out = append(out, '@')
	out = append(out, hostname...)
	out = append(out, '>')
	return string(out), nil
}

// VerifyCRAM checks a "user hexdigest" response and returns the authenticated user.
//
// Ported from subversion/libsvn_ra_svn/cram.c (1.15.0): svn_ra_svn_cram_server, compute_digest
func (db *DB) VerifyCRAM(challenge, response string) (string, bool) {
	user, failure := db.VerifyCRAMResponse(challenge, response)
	return user, failure == ""
}

// VerifyCRAMResponse returns the authenticated user or svnserve's wire failure
// message. Unlike VerifyCRAM this distinguishes unknown users from bad passwords.
func (db *DB) VerifyCRAMResponse(challenge, response string) (string, string) {
	if len(challenge) > maxCRAMChallengeBytes || len(response) > maxCRAMResponseBytes {
		return "", cramErrMalformed
	}
	sep := strings.LastIndexByte(response, ' ')
	if sep < 0 || len(response)-sep-1 != cramDigestHexLen || strings.IndexByte(response, 0) >= 0 {
		return "", cramErrMalformed
	}
	digest := response[sep+1:]
	for i := range len(digest) {
		c := digest[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return "", cramErrMalformed
	}
	user := response[:sep]
	// Lookup trims option names, but whitespace in the response is significant.
	if db == nil || db.doc == nil || user == "" || strings.TrimSpace(user) != user {
		return "", cramErrUserNotFound
	}
	password, found := db.doc.Lookup(cramUsersSection, user)
	if !found {
		return "", cramErrUserNotFound
	}
	mac := hmac.New(md5.New, []byte(password))
	_, _ = io.WriteString(mac, challenge)
	var sumBuf [md5.Size]byte
	var expected, got [cramDigestHexLen]byte
	hex.Encode(expected[:], mac.Sum(sumBuf[:0]))
	copy(got[:], digest)
	if subtle.ConstantTimeCompare(expected[:], got[:]) != 1 {
		return "", cramErrBadPassword
	}
	return user, ""
}
