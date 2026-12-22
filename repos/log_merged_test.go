package repos_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLogMergedHandlerError(t *testing.T) {
	ctx := t.Context()
	repo := historyRepo(t)
	store, err := fs.Open(ctx, repo.Path())
	mustHistory(t, err)
	txn, err := store.BeginTxn(ctx, 6)
	mustHistory(t, err)
	root, err := txn.Root(ctx)
	mustHistory(t, err)
	mustHistory(t, root.ChangeNodeProp(ctx, "/other", "svn:mergeinfo", []byte("/old:2-3")))
	_, err = txn.Commit(ctx, nil, false)
	mustHistory(t, err)

	stop := errors.New("stop on merged revision")
	var got []svn.Revnum
	opts := ra.LogOptions{Paths: []string{"other"}, Start: 7, End: 0, IncludeMerged: true}
	err = repo.Log(ctx, opts, func(entry *svn.LogEntry) error {
		got = append(got, entry.Revision)
		if entry.Revision == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || errors.Unwrap(err) != nil {
		t.Fatalf("Log returned %v, want unwrapped handler error", err)
	}
	if want := []svn.Revnum{7, 3, 2}; !slices.Equal(got, want) {
		t.Errorf("revisions %v, want %v", got, want)
	}
}
