package svnsync

import (
	"context"
	"errors"
	"maps"
	"math"
	"strconv"
	"strings"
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

func TestInitRejectsSelfSync(t *testing.T) {
	t.Parallel()
	const existingLock = "other-host:existing-token"
	cases := []struct {
		name           string
		disableLocking bool
		stealLock      bool
	}{
		{"disable_locking", true, false},
		{"default_locking", false, false},
		{"steal_lock", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Stub with only URL() implemented ensures no target check or lock RPC runs.
			stub := stubSameURLSession{}
			mStub := Mirror{
				Source:         stub,
				Destination:    stub,
				DisableLocking: tc.disableLocking,
				StealLock:      tc.stealLock,
			}
			if err := mStub.Init(t.Context(), false); !errors.Is(err, aprEINVAL) {
				t.Fatalf("stub self-sync Init = %v, want APR_EINVAL (%d)", err, aprEINVAL)
			}

			// Real in-memory repo with an active lock verifies the lock is neither waited on nor stolen/deleted.
			s := memory(t, "self-sync-"+tc.name)
			check(t, s.ChangeRevProp(t.Context(), 0, lock, []byte(existingLock), nil, true))
			m := Mirror{
				Source:         s,
				Destination:    s,
				DisableLocking: tc.disableLocking,
				StealLock:      tc.stealLock,
			}
			err := m.Init(t.Context(), false)
			if !errors.Is(err, aprEINVAL) || !strings.Contains(err.Error(), "Cannot initialize a repository with itself") {
				t.Fatalf("self-sync Init = %v, want self-sync APR_EINVAL", err)
			}
			if got := prop(t, s, 0, lock); got != existingLock {
				t.Fatalf("existing lock = %q, want %q untouched", got, existingLock)
			}
		})
	}
}

type maxInt64CommitEditor struct {
	delta.Editor
	rev      svn.Revnum
	callback func(*ra.CommitInfo) error
}

func (e *maxInt64CommitEditor) CloseEdit(context.Context) error {
	if e.callback != nil {
		return e.callback(&ra.CommitInfo{Revision: e.rev})
	}
	return nil
}

type maxInt64Session struct {
	ra.Session
	url        string
	uuid       string
	latest     svn.Revnum
	rev0Props  svn.Props
	replayFunc func(
		ctx context.Context,
		start, end svn.Revnum,
		begin func(svn.Revnum, svn.Props) (delta.Editor, error),
		finish func(svn.Revnum, svn.Props, delta.Editor) error,
	) error
}

func (s *maxInt64Session) URL() string                                        { return s.url }
func (s *maxInt64Session) RepositoryRoot(context.Context) (string, error)     { return s.url, nil }
func (s *maxInt64Session) UUID(context.Context) (string, error)               { return s.uuid, nil }
func (s *maxInt64Session) LatestRevision(context.Context) (svn.Revnum, error) { return s.latest, nil }

func (s *maxInt64Session) HasCapability(context.Context, ra.Capability) (bool, error) {
	return true, nil
}

func (s *maxInt64Session) RevProps(_ context.Context, r svn.Revnum) (svn.Props, error) {
	if r == 0 {
		return maps.Clone(s.rev0Props), nil
	}
	return svn.Props{}, nil
}

func (s *maxInt64Session) RevProp(_ context.Context, r svn.Revnum, name string) ([]byte, bool, error) {
	if r != 0 {
		return nil, false, nil
	}
	v, ok := s.rev0Props[name]
	return v, ok, nil
}

func (s *maxInt64Session) ChangeRevProp(_ context.Context, r svn.Revnum, name string, value, _ []byte, _ bool) error {
	if r != 0 {
		return nil
	}
	if value == nil {
		delete(s.rev0Props, name)
	} else {
		s.rev0Props[name] = append([]byte(nil), value...)
	}
	return nil
}

func (s *maxInt64Session) GetCommitEditor(_ context.Context, _ svn.Props, _ map[string]string, _ bool, cb func(*ra.CommitInfo) error) (delta.Editor, error) {
	return &maxInt64CommitEditor{Editor: delta.Noop(), rev: s.latest + 1, callback: cb}, nil
}

func (s *maxInt64Session) ReplayRange(
	ctx context.Context,
	start, end, _ svn.Revnum,
	_ bool,
	begin func(svn.Revnum, svn.Props) (delta.Editor, error),
	finish func(svn.Revnum, svn.Props, delta.Editor) error,
) error {
	return s.replayFunc(ctx, start, end, begin, finish)
}

func TestSyncMaxInt64Boundary(t *testing.T) {
	t.Parallel()
	const (
		prevRev = svn.Revnum(math.MaxInt64 - 1)
		maxRev  = svn.Revnum(math.MaxInt64)
	)
	newSessions := func(replayFn func(
		ctx context.Context,
		start, end svn.Revnum,
		begin func(svn.Revnum, svn.Props) (delta.Editor, error),
		finish func(svn.Revnum, svn.Props, delta.Editor) error,
	) error,
	) (*maxInt64Session, *maxInt64Session) {
		src := &maxInt64Session{
			url:        "mem://src",
			uuid:       "src-uuid",
			latest:     maxRev,
			replayFunc: replayFn,
		}
		dst := &maxInt64Session{
			url:    "mem://dst",
			uuid:   "dst-uuid",
			latest: prevRev,
			rev0Props: svn.Props{
				fromURL:  []byte(src.url),
				fromUUID: []byte(src.uuid),
				last:     []byte(strconv.FormatInt(int64(prevRev), revParseBase)),
			},
		}
		return src, dst
	}

	t.Run("complete_at_max_int64", func(t *testing.T) {
		t.Parallel()
		src, dst := newSessions(func(_ context.Context, start, end svn.Revnum, begin func(svn.Revnum, svn.Props) (delta.Editor, error), finish func(svn.Revnum, svn.Props, delta.Editor) error) error {
			if start != maxRev || end != maxRev {
				t.Fatalf("ReplayRange(%d, %d), want (%d, %d)", start, end, maxRev, maxRev)
			}
			props := svn.Props{"svn:log": []byte("max rev")}
			ed, err := begin(maxRev, props)
			if err != nil {
				return err
			}
			return finish(maxRev, props, ed)
		})
		m := Mirror{Source: src, Destination: dst, DisableLocking: true}
		if err := m.Sync(t.Context()); err != nil {
			t.Fatalf("Sync at MaxInt64 = %v, want nil", err)
		}
		if got := string(dst.rev0Props[last]); got != strconv.FormatInt(math.MaxInt64, revParseBase) {
			t.Fatalf("last merged rev = %q, want %d", got, int64(maxRev))
		}
		if _, ok := dst.rev0Props[copying]; ok {
			t.Fatalf("currently-copying not cleared: %q", dst.rev0Props[copying])
		}
	})

	t.Run("incomplete_at_max_int64", func(t *testing.T) {
		t.Parallel()
		src, dst := newSessions(func(_ context.Context, _, _ svn.Revnum, _ func(svn.Revnum, svn.Props) (delta.Editor, error), _ func(svn.Revnum, svn.Props, delta.Editor) error) error {
			return nil
		})
		m := Mirror{Source: src, Destination: dst, DisableLocking: true}
		if err := m.Sync(t.Context()); !errors.Is(err, svn.ErrIncompleteData) {
			t.Fatalf("incomplete Sync at MaxInt64 = %v, want ErrIncompleteData", err)
		}
	})

	t.Run("extra_revision_after_max_int64", func(t *testing.T) {
		t.Parallel()
		src, dst := newSessions(func(_ context.Context, _, _ svn.Revnum, begin func(svn.Revnum, svn.Props) (delta.Editor, error), finish func(svn.Revnum, svn.Props, delta.Editor) error) error {
			props := svn.Props{"svn:log": []byte("max rev")}
			ed, err := begin(maxRev, props)
			if err != nil {
				return err
			}
			if err = finish(maxRev, props, ed); err != nil {
				return err
			}
			_, err = begin(maxRev, props)
			return err
		})
		m := Mirror{Source: src, Destination: dst, DisableLocking: true}
		if err := m.Sync(t.Context()); !errors.Is(err, svn.ErrIncompleteData) {
			t.Fatalf("extra revision after MaxInt64 = %v, want ErrIncompleteData", err)
		}
	})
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
