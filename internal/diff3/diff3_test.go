package diff3

import (
	"context"
	"errors"
	"testing"

	"github.com/otuschhoff/go-svn/internal/diff"
)

func TestMerge(t *testing.T) {
	tests := []struct {
		name       string
		base, mine string
		theirs     string
		want       string
		conflict   bool
	}{
		{name: "separate edits", base: "a\nb\nc\n", mine: "A\nb\nc\n", theirs: "a\nb\nC\n", want: "A\nb\nC\n"},
		{name: "Apache merge swap with local deletion", base: "a\nb\nc\nd\n", mine: "a\nc\nd\n", theirs: "b\na\nc\nd\n", want: "b\na\nc\nd\n"},
		{name: "append after removed line", base: "a\nb\n", mine: "a\nb\nc\n", theirs: "a\n", want: "a\n<<<<<<< .mine\nb\nc\n||||||| .r1\nb\n=======\n>>>>>>> .r2\n", conflict: true},
		{name: "incoming edit bridges two local edits", base: "a\nb\nc\nd\ne\n", mine: "AB\nc\nDE\n", theirs: "a\nBCD\ne\n", want: "<<<<<<< .mine\nAB\nc\nDE\n||||||| .r1\na\nb\nc\nd\ne\n=======\na\nBCD\ne\n>>>>>>> .r2\n", conflict: true},
		{name: "same edit", base: "a\n", mine: "b\n", theirs: "b\n", want: "b\n"},
		{name: "conflict", base: "a\n", mine: "mine\n", theirs: "theirs\n", want: "<<<<<<< .mine\nmine\n||||||| .r1\na\n=======\ntheirs\n>>>>>>> .r2\n", conflict: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := Merge([]byte(test.base), []byte(test.mine), []byte(test.theirs), ".r1", ".r2")
			if string(result.Contents) != test.want || result.Conflicted != test.conflict {
				t.Fatalf("Merge = (%q, %v), want (%q, %v)", result.Contents, result.Conflicted, test.want, test.conflict)
			}
		})
	}
}

func TestMergeWithFavorContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := MergeWithFavorContext(ctx, []byte("a\n"), []byte("b\n"), []byte("c\n"), ".mine", ".r1", ".r2", diff.Options{}, Markers)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
