package svnsync

import (
	"context"
	"errors"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestNilContextAndNilSessionGuards(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	if _, err := Info(nilCtx, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Info(nil, nil) = %v, want ErrIncorrectParams", err)
	}
	m := Mirror{}
	if err := m.Init(nilCtx, false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Mirror{}.Init(nil) = %v, want ErrIncorrectParams", err)
	}
	if err := m.Sync(nilCtx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Mirror{}.Sync(nil) = %v, want ErrIncorrectParams", err)
	}
	if err := m.CopyRevProps(nilCtx, 0, 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Mirror{}.CopyRevProps(nil) = %v, want ErrIncorrectParams", err)
	}
}

type stubSameURLSession struct{ ra.Session }

func (stubSameURLSession) URL() string { return "file:///same/repo" }
func (stubSameURLSession) RepositoryRoot(context.Context) (string, error) {
	return "file:///same/repo", nil
}

func (stubSameURLSession) HasCapability(context.Context, ra.Capability) (bool, error) {
	return true, nil
}

func TestInitRejectsSelfSync(t *testing.T) {
	t.Parallel()
	s := stubSameURLSession{}
	m := Mirror{Source: s, Destination: s, DisableLocking: true}
	err := m.Init(t.Context(), false)
	if !errors.Is(err, aprEINVAL) {
		t.Fatalf("self-sync Init = %v, want APR_EINVAL (%d)", err, aprEINVAL)
	}
}

type nilRootEditor struct {
	delta.Editor
	closed bool
}

func (e *nilRootEditor) OpenRoot(context.Context, svn.Revnum) (delta.DirEditor, error) {
	return nil, nil //nolint:nilnil // tests defensive guard against a nil DirEditor with nil error
}

func (e *nilRootEditor) CloseEdit(context.Context) error {
	e.closed = true
	return nil
}

func TestEditorCloseEditNilRootGuard(t *testing.T) {
	t.Parallel()
	inner := &nilRootEditor{}
	ed := &editor{Editor: inner, operation: &operation{}}
	if err := ed.CloseEdit(t.Context()); err != nil || !inner.closed {
		t.Fatalf("CloseEdit = %v (closed=%v), want (nil, true)", err, inner.closed)
	}
}

func TestRemoveR0LeadingAndNonLeadingConformity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"untouched", "/trunk:1-5,7*", "/trunk:1-5,7*"},
		{"leading_zero_only", "/a:0\n/b:1-2", "/b:1-2"},
		{"leading_zero_star", "/a:0*,3-5", "/a:3-5"},
		{"leading_zero_to_one", "/a:0-1,4", "/a:1,4"},
		{"leading_zero_to_one_star", "/a:0-1*,4", "/a:1*,4"},
		{"leading_zero_to_ten", "/a:0-10", "/a:1-10"},
		{"non_leading_zero_range", "/a:5,0-3", "/a:5,1-3"},
		{"non_leading_zero_single", "/a:2-4,0", "/a:2-4"},
		{"non_leading_zero_zero_star", "/a:2-4,0-0*,7", "/a:2-4,7"},
		{"non_leading_zero_to_one_star", "/a:2-4,0-1*", "/a:2-4,1*"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := removeR0([]byte(tc.in))
			if err != nil || string(got) != tc.want {
				t.Fatalf("removeR0(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
			}
		})
	}
}

func TestNormalizeEncodingFastPathAndISO8859_3(t *testing.T) {
	t.Parallel()
	// Pure ASCII under ISO-8859-1 / ISO-8859-3 preserves bytes without corrupting content.
	for _, enc := range []string{"ISO-8859-1", "iso-8859-3"} {
		op := &operation{Mirror: Mirror{SourcePropEncoding: enc}}
		in := []byte("plain ascii\n")
		got, err := op.normalize(in, nil)
		if err != nil || string(got) != string(in) {
			t.Fatalf("normalize(%s, ascii) = (%q, %v)", enc, got, err)
		}
	}
	// Non-ASCII ISO-8859-3 decodes valid bytes and rejects undefined byte 0xA5.
	op3 := &operation{Mirror: Mirror{SourcePropEncoding: "ISO-8859-3"}}
	if got, err := op3.normalize([]byte{0xA1}, nil); err != nil || string(got) != "Ħ" {
		t.Fatalf("ISO-8859-3 0xA1 = (%q, %v), want Ħ", got, err)
	}
	if _, err := op3.normalize([]byte{0xA5}, nil); err == nil {
		t.Fatal("ISO-8859-3 accepted undefined byte 0xA5")
	}
}
