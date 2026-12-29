package svnproto

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLockPreservesErrFSBadLockTokenFromPreLockHook(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	parentDir := t.TempDir()
	repoDir := filepath.Join(parentDir, "repo")
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	txn, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/iota", "/mu"} {
		if err = root.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = root.ApplyText(ctx, p, strings.NewReader("content\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = repo.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	confDir := filepath.Join(repoDir, "conf")
	if err = os.WriteFile(filepath.Join(confDir, "svnserve.conf"), []byte("[general]\nanon-access = none\nauth-access = write\npassword-db = passwd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(confDir, "passwd"), []byte("[users]\njrandom = rayjandom\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Install a pre-lock hook returning an invalid non-opaquelocktoken token
	// (reproducing Apache Subversion 1.15.0 lock_tests.py #43 lock_invalid_token).
	hooksDir := filepath.Join(repoDir, "hooks")
	if runtime.GOOS == "windows" {
		if err = os.WriteFile(filepath.Join(hooksDir, "pre-lock.bat"), []byte("@echo badscheme:token\r\n@exit /b 0\r\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	} else {
		if err = os.WriteFile(filepath.Join(hooksDir, "pre-lock"), []byte("#!/bin/sh\nprintf 'тест'\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Locator: server.Locator{Root: parentDir}}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	cb := &ra.Callbacks{Config: config.New()}
	cb.Auth.Prompt.Simple = func(context.Context, string, string, bool) (*auth.Credentials, error) {
		return &auth.Credentials{Username: "jrandom", Password: "rayjandom"}, nil
	}
	sess, _, err := ra.Open(ctx, "svn://"+ln.Addr().String()+"/repo", cb)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	// 1. Single-target lock-many / lock with invalid pre-lock token must preserve
	//    E160037 (ErrFSBadLockToken) and "expected 'opaquelocktoken'".
	var cbErrors []error
	lockErr := sess.Lock(ctx, map[string]svn.Revnum{"iota": 1, "mu": 1}, "lock msg", false, func(_ string, _ *svn.Lock, itemErr error) error {
		if itemErr != nil {
			cbErrors = append(cbErrors, itemErr)
		}
		return nil
	})
	if lockErr != nil {
		t.Fatalf("sess.Lock batch returned transport error: %v", lockErr)
	}
	if len(cbErrors) != 2 {
		t.Fatalf("len(cbErrors) = %d, want 2: %v", len(cbErrors), cbErrors)
	}
	for _, itemErr := range cbErrors {
		if !errors.Is(itemErr, svn.ErrFSBadLockToken) {
			t.Fatalf("item lock error = %v, want ErrFSBadLockToken (E160037)", itemErr)
		}
		if !strings.Contains(itemErr.Error(), "expected 'opaquelocktoken'") {
			t.Fatalf("item lock error message = %q, want opaquelocktoken scheme diagnostic", itemErr.Error())
		}
	}

	// 2. Unit-check lockOpError on unlock=true still rewrites ErrFSBadLockToken
	//    to ErrFSNoSuchLock ("No lock on path ..."), preserving unlock_wrong_token (#32).
	rootURL := "svn://" + ln.Addr().String() + "/repo"
	localSess, err := ralocal.NewSession(repo, rootURL, rootURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = localSess.Close() })
	conn := &connection{session: localSess, root: rootURL}
	badTokErr := svn.NewError(svn.ErrFSBadLockToken, "bad token")
	onLock := conn.lockOpError(ctx, "iota", 1, false, badTokErr)
	if !errors.Is(onLock, svn.ErrFSBadLockToken) {
		t.Fatalf("lockOpError(unlock=false) = %v, want ErrFSBadLockToken", onLock)
	}
	onUnlock := conn.lockOpError(ctx, "iota", svn.InvalidRevnum, true, badTokErr)
	if !errors.Is(onUnlock, svn.ErrFSNoSuchLock) || !strings.Contains(onUnlock.Error(), "No lock on path '/iota'") {
		t.Fatalf("lockOpError(unlock=true) = %v, want ErrFSNoSuchLock", onUnlock)
	}
}
