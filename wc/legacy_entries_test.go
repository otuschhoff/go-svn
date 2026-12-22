package wc

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestReadEntriesEscapes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	admin := filepath.Join(root, ".svn")
	if err := os.Mkdir(admin, 0o700); err != nil {
		t.Fatal(err)
	}
	const header = "10\n\ndir\n1\nfile:///repo\n\f\n"
	for _, tc := range []struct {
		name string
		want error
	}{
		{`a\x20b\x21`, nil},
		{`..\x2ff`, svn.ErrWCCorrupt},
		{`\x5fSVN`, svn.ErrWCCorrupt},
		{`f\x0`, svn.ErrWCCorrupt},
		{`f\xgg`, strconv.ErrSyntax},
	} {
		data := header + tc.name + "\nfile\n\f\n"
		if err := os.WriteFile(filepath.Join(admin, "entries"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		entries, err := readEntries(root)
		if !errors.Is(err, tc.want) || err == nil && entries["a b!"]["kind"] != "file" {
			t.Fatalf("readEntries(%q) = %v, %v; want %v", tc.name, entries, err, tc.want)
		}
	}
}

func TestOldHashBinaryValues(t *testing.T) {
	t.Parallel()
	const record = "K 1\nk\nV 3\n\x00\nx\n"
	props, rest, err := oldHash([]byte(record + "END\nnext\n"))
	if err != nil || string(props["k"]) != "\x00\nx" || string(rest) != "next\n" {
		t.Fatalf("oldHash = %q, %q, %v", props, rest, err)
	}
	for _, invalid := range []string{record, "K -1\n", "K 1\nk\nV 1\nx", "K 1\nk\nK 0\n\nEND\n"} {
		if _, _, parseErr := oldHash([]byte(invalid)); !errors.Is(parseErr, svn.ErrWCCorrupt) {
			t.Fatalf("oldHash(%q) = %v, want corruption", invalid, parseErr)
		}
	}
}
