package wc

import (
	"context"
	"io"
	"testing"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func closeTestResource(t testing.TB, resource io.Closer) {
	t.Helper()
	if err := resource.Close(); err != nil {
		t.Errorf("close %T: %v", resource, err)
	}
}

func openTestSession(ctx context.Context, t *testing.T, rawURL string) ra.Session {
	t.Helper()
	session, _, err := ra.Open(ctx, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func checkoutTestWorkingCopy(ctx context.Context, t *testing.T, session ra.Session, destination string, revision svn.Revnum, options UpdateOptions) *Database {
	t.Helper()
	database, err := Checkout(ctx, session, destination, revision, options)
	if err != nil {
		t.Fatal(err)
	}
	return database
}
