package svn

import (
	"errors"
	"testing"
)

func TestChecksumVectors(t *testing.T) {
	tests := []struct {
		kind ChecksumKind
		data string
		want string
	}{
		{ChecksumMD5, "", "d41d8cd98f00b204e9800998ecf8427e"},
		{ChecksumSHA1, "", "da39a3ee5e6b4b0d3255bfef95601890afd80709"},
		{ChecksumFNV1a32, "", "811c9dc5"},
		{ChecksumMD5, "abcde", "ab56b4d92b40713acc5af89985d4b786"},
		{ChecksumSHA1, "abcde", "03de6c570bfe24bfc328ccd7ca46b76eadaf4334"},
		{ChecksumFNV1a32, "abcde", "749bcf08"},
	}
	for _, test := range tests {
		sum := Sum(test.kind, []byte(test.data))
		if got := sum.Hex(); got != test.want {
			t.Errorf("Sum(%s, %q) = %q, want %q", test.kind, test.data, got, test.want)
		}
		if sum.IsEmpty() != (test.data == "") {
			t.Errorf("Sum(%s, %q).IsEmpty() = %v", test.kind, test.data, sum.IsEmpty())
		}
	}
}

func TestChecksumParseAndSerialize(t *testing.T) {
	for _, value := range []string{
		"$md5 $ab56b4d92b40713acc5af89985d4b786",
		"$sha1$03de6c570bfe24bfc328ccd7ca46b76eadaf4334",
		"$fnv1$749bcf08",
	} {
		checksum, err := ParseChecksum(value)
		if err != nil {
			t.Fatal(err)
		}
		if checksum.Serialize() != value {
			t.Errorf("round trip = %q, want %q", checksum.Serialize(), value)
		}
	}
}

func TestChecksumRejectsMalformedInput(t *testing.T) {
	for _, value := range []string{"", "$sha1$abc", "$what$deadbeef", "gggggggg"} {
		if _, err := ParseChecksum(value); !errors.Is(err, ErrBadChecksumParse) {
			t.Errorf("ParseChecksum(%q) error = %v", value, err)
		}
	}
	if _, err := ParseChecksumHex(ChecksumKind(99), "deadbeef"); !errors.Is(err, ErrBadChecksumKind) {
		t.Errorf("ParseChecksumHex(unknown kind) = %v, want ErrBadChecksumKind", err)
	}
}

func TestChecksumSerializeAllocAndEmptyImmutability(t *testing.T) {
	sum := Sum(ChecksumSHA1, []byte("abcde"))
	if allocs := testing.AllocsPerRun(50, func() {
		if s := sum.Serialize(); s != "$sha1$03de6c570bfe24bfc328ccd7ca46b76eadaf4334" {
			t.Fatal(s)
		}
	}); allocs > 1 {
		t.Fatalf("Checksum.Serialize() allocs/op = %v, want <= 1", allocs)
	}

	// Mutating exported EmptyMD5.Digest in place (if a caller ever did so by
	// mistake) must not corrupt IsEmpty(): evaluate while mutated, then restore.
	orig := EmptyMD5.Digest[0]
	EmptyMD5.Digest[0] ^= 0xff
	freshEmpty := Sum(ChecksumMD5, nil)
	isEmptyWhileMutated := freshEmpty.IsEmpty()
	EmptyMD5.Digest[0] = orig
	if !isEmptyWhileMutated {
		t.Fatal("IsEmpty() depended on mutable EmptyMD5.Digest slice")
	}
	if got := ChecksumKind(99).String(); got != "ChecksumKind(99)" {
		t.Fatalf("ChecksumKind(99).String() = %q, want ChecksumKind(99)", got)
	}
}
