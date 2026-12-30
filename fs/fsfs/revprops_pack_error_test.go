package fsfs

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestRevisionPropsCorruptPack(t *testing.T) {
	t.Parallel()
	f, err := Open(t.Context(), extractFixture(t, 8))
	txnOK(t, err)
	defer func() { txnOK(t, f.Close()) }()
	name, _, err := f.revpropPathResolved(t.Context(), 1, true)
	txnOK(t, err)
	txnOK(t, os.Remove(name))
	_, err = f.RevisionProps(t.Context(), 1)
	if !errors.Is(err, svn.ErrFSPackedRevpropReadFailure) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing pack: %v", err)
	}
	txnOK(t, os.WriteFile(name, nil, 0o600))
	_, err = f.RevisionProps(t.Context(), 1)
	if !errors.Is(err, svn.ErrFSPackedRevpropReadFailure) || strings.Count(err.Error(), svn.ErrFSPackedRevpropReadFailure.Error()) != 1 {
		t.Fatalf("expected a single packed revprop diagnostic, got %v", err)
	}
}
