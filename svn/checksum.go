package svn

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"strings"
)

// ChecksumKind identifies a digest algorithm used by Subversion.
type ChecksumKind uint8

// Checksum algorithms, numbered as in svn_checksum_kind_t.
const (
	ChecksumMD5 ChecksumKind = iota
	ChecksumSHA1
	ChecksumFNV1a32
)

// Checksum is a digest together with the algorithm that produced it.
type Checksum struct {
	Kind   ChecksumKind
	Digest []byte
}

// Digests of empty content, one per supported algorithm. Treat them as read-only.
var (
	EmptyMD5     = Sum(ChecksumMD5, nil)     //nolint:gochecknoglobals // Exported API; a digest slice cannot be a constant.
	EmptySHA1    = Sum(ChecksumSHA1, nil)    //nolint:gochecknoglobals // Exported API; a digest slice cannot be a constant.
	EmptyFNV1a32 = Sum(ChecksumFNV1a32, nil) //nolint:gochecknoglobals // Exported API; a digest slice cannot be a constant.
)

func (kind ChecksumKind) String() string {
	switch kind {
	case ChecksumMD5:
		return "md5"
	case ChecksumSHA1:
		return "sha1"
	case ChecksumFNV1a32:
		return "fnv1"
	default:
		return fmt.Sprintf("ChecksumKind(%d)", kind)
	}
}

// Sum returns the checksum of data. An unknown kind yields a Checksum without a digest.
func Sum(kind ChecksumKind, data []byte) Checksum {
	var digest []byte
	switch kind {
	case ChecksumMD5:
		sum := md5.Sum(data)
		digest = sum[:]
	case ChecksumSHA1:
		sum := sha1.Sum(data)
		digest = sum[:]
	case ChecksumFNV1a32:
		hash := fnv.New32a()
		_, _ = hash.Write(data)
		digest = make([]byte, 4)
		binary.BigEndian.PutUint32(digest, hash.Sum32())
	default:
		return Checksum{Kind: kind}
	}
	return Checksum{Kind: kind, Digest: digest}
}

// ParseChecksum parses a serialized ("$md5 $...", "$sha1$...", "$fnv1$...") or bare hex checksum.
func ParseChecksum(value string) (Checksum, error) {
	switch {
	case strings.HasPrefix(value, "$md5 $"):
		return ParseChecksumHex(ChecksumMD5, value[len("$md5 $"):])
	case strings.HasPrefix(value, "$md5$"):
		return ParseChecksumHex(ChecksumMD5, value[len("$md5$"):])
	case strings.HasPrefix(value, "$sha1$"):
		return ParseChecksumHex(ChecksumSHA1, value[len("$sha1$"):])
	case strings.HasPrefix(value, "$fnv1$"):
		return ParseChecksumHex(ChecksumFNV1a32, value[len("$fnv1$"):])
	}
	switch len(value) {
	case md5.Size * 2:
		return ParseChecksumHex(ChecksumMD5, value)
	case sha1.Size * 2:
		return ParseChecksumHex(ChecksumSHA1, value)
	case 8:
		return ParseChecksumHex(ChecksumFNV1a32, value)
	default:
		return Checksum{}, NewError(ErrBadChecksumParse, "invalid checksum prefix or length")
	}
}

// ParseChecksumHex decodes a fixed-length hex digest for kind.
func ParseChecksumHex(kind ChecksumKind, value string) (Checksum, error) {
	want := checksumSize(kind)
	if want == 0 {
		return Checksum{}, NewError(ErrBadChecksumKind, kind.String())
	}
	if len(value) != want*2 {
		return Checksum{}, NewError(ErrBadChecksumParse, fmt.Sprintf("%s checksum has %d hex digits, want %d", kind, len(value), want*2))
	}
	digest, err := hex.DecodeString(value)
	if err != nil {
		return Checksum{}, Wrap(ErrBadChecksumParse, "", err)
	}
	return Checksum{Kind: kind, Digest: digest}, nil
}

func checksumSize(kind ChecksumKind) int {
	switch kind {
	case ChecksumMD5:
		return md5.Size
	case ChecksumSHA1:
		return sha1.Size
	case ChecksumFNV1a32:
		return 4
	default:
		return 0
	}
}

// Hex returns the digest as lowercase hexadecimal, without a kind prefix.
func (checksum Checksum) Hex() string { return hex.EncodeToString(checksum.Digest) }

func (checksum Checksum) String() string { return checksum.Hex() }

// Serialize returns the kind-prefixed form that ParseChecksum accepts, such as "$sha1$...".
func (checksum Checksum) Serialize() string {
	prefix := "$" + checksum.Kind.String() + "$"
	if checksum.Kind == ChecksumMD5 {
		prefix = "$md5 $"
	}
	return prefix + checksum.Hex()
}

// Equal reports whether both the kinds and the digests match.
func (checksum Checksum) Equal(other Checksum) bool {
	return checksum.Kind == other.Kind && bytes.Equal(checksum.Digest, other.Digest)
}

// IsEmpty reports whether checksum matches the empty-content digest for its kind.
func (checksum Checksum) IsEmpty() bool {
	switch checksum.Kind {
	case ChecksumMD5:
		return bytes.Equal(checksum.Digest, EmptyMD5.Digest)
	case ChecksumSHA1:
		return bytes.Equal(checksum.Digest, EmptySHA1.Digest)
	case ChecksumFNV1a32:
		return bytes.Equal(checksum.Digest, EmptyFNV1a32.Digest)
	default:
		return len(checksum.Digest) == 0
	}
}
