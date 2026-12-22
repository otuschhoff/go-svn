package main

import (
	"bytes"
	"testing"
)

func TestNormalizeClientIdentity(t *testing.T) {
	input := []byte("( 35:SVN/1.14.5 (arm-apple-darwin25.6.0) )")
	got := normalizeClientIdentity(input)
	want := []byte("( 20:SVN/fixture (go-svn) )")
	if !bytes.Equal(got, want) {
		t.Fatalf("normalizeClientIdentity() = %q, want %q", got, want)
	}
}

func TestNormalizeClientIdentityMalformed(t *testing.T) {
	input := []byte("missing-length:SVN/client")
	if got := normalizeClientIdentity(input); !bytes.Equal(got, input) {
		t.Fatalf("malformed input changed: %q", got)
	}
}

func TestCanonicalizeWireSortsOnlyAdjacentPropertyCommands(t *testing.T) {
	const (
		first     = "( change-file-prop ( 1:f 1:a ( ) ) ) "
		second    = "( change-file-prop ( 1:f 1:b ( ) ) ) "
		closeFile = "( close-file ( 1:f ( ) ) ) "
		after     = "( change-dir-prop ( 1:d 1:c ( ) ) ) "
	)
	got, err := canonicalizeWire([]byte(second + first + closeFile + after))
	if err != nil {
		t.Fatal(err)
	}
	if want := first + second + closeFile + after; string(got) != want {
		t.Fatalf("canonicalizeWire() = %q, want %q", got, want)
	}
}
