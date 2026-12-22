package wc

import (
	"errors"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestApplyAutoPropsPrecedence(t *testing.T) {
	t.Parallel()
	dest := make(svn.Props)
	config := map[string]string{"*.txt": `source=config; note="a;;b"`}
	sources := [][]byte{[]byte("*.TXT = source=root\n*.go=ignored=yes"), []byte("file.txt=source=parent")}
	if err := ApplyAutoProps("dir/FILE.TXT", dest, config, sources); err != nil {
		t.Fatal(err)
	}
	if len(dest) != 2 || string(dest["source"]) != "parent" || string(dest["note"]) != "a;b" {
		t.Fatalf("automatic properties = %q", dest)
	}
	if err := ApplyAutoProps("file.txt", dest, nil, [][]byte{[]byte("*=invalid name=value")}); !errors.Is(err, svn.ErrClientPropertyName) {
		t.Fatalf("invalid property name: %v", err)
	}
}
