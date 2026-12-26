package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/svnproto"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

// Only the injected function can reach repo.invalid, so an operation that connects without it fails.
func TestDialContextReachesEveryConnection(t *testing.T) {
	for name, storePristine := range map[string]bool{"stored text bases": true, "optional text bases": false} {
		t.Run(name, func(t *testing.T) { testDialContext(t, storePristine) })
	}
}

func testDialContext(t *testing.T, storePristine bool) {
	ctx, dir := t.Context(), t.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(dir, "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.Close(); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{ //nolint:gosec // credentials of the test server
		"svnserve.conf": "[general]\nanon-access = none\nauth-access = write\npassword-db = passwd\n",
		"passwd":        "[users]\nuser = secret\n",
	} {
		if err = os.WriteFile(filepath.Join(dir, "repo", "conf", name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &svnproto.Server{Locator: server.Locator{Root: dir}}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.WithoutCancel(ctx))
		if serveErr := <-served; !errors.Is(serveErr, svnproto.ErrServerClosed) {
			t.Error(serveErr)
		}
	})

	const root = "svn://repo.invalid/repo"
	calls := 0
	refused := errors.New("refused")
	refuse := false
	password := "secret"
	c := New(&ra.Callbacks{Auth: auth.Baton{DefaultUsername: "user", DefaultPassword: &password}, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		calls++
		if refuse {
			return nil, refused
		}
		if address != "repo.invalid:3690" {
			t.Errorf("dialed %s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
	}})
	working := filepath.Join(dir, "wc")
	file := filepath.Join(working, "trunk", "f")
	write := func(name, text string) {
		t.Helper()
		if writeErr := os.WriteFile(name, []byte(text), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	commit := func(ctx context.Context) error {
		_, commitErr := c.Commit(ctx, working, wc.CommitOptions{Depth: svn.DepthInfinity, RevisionProperties: svn.Props{"svn:log": []byte("m")}})
		return commitErr
	}
	update := func(ctx context.Context) error {
		_, updateErr := c.Update(ctx, working, svn.InvalidRevnum, wc.UpdateOptions{Depth: svn.DepthInfinity})
		return updateErr
	}
	head := svn.Revision{Kind: svn.RevisionHead}
	step := func(name string, run func(context.Context) error) {
		t.Helper()
		before := calls
		if stepErr := run(ctx); stepErr != nil {
			t.Fatalf("%s: %v", name, stepErr)
		}
		if calls == before {
			t.Errorf("%s did not connect", name)
		}
	}
	step("mkdir URL", func(ctx context.Context) error {
		_, stepErr := c.MkdirURL(ctx, root, []string{"trunk", "ext"}, false, svn.Props{"svn:log": []byte("m")})
		return stepErr
	})
	step("checkout", func(ctx context.Context) error {
		_, stepErr := c.Checkout(ctx, root, working, svn.InvalidRevnum, wc.UpdateOptions{Depth: svn.DepthInfinity, StorePristine: &storePristine})
		return stepErr
	})
	write(file, "one\n")
	if err = c.Add(ctx, file, wc.AddOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = c.SetProperty(ctx, filepath.Join(working, "trunk"), "svn:externals", []byte("^/ext nested\n"+root+"/ext absolute\n"), false); err != nil {
		t.Fatal(err)
	}
	step("commit", commit)
	step("update with externals", update)
	write(file, "two\n")
	step("commit an edit", commit)
	step("update", update)
	step("status -u", func(ctx context.Context) error {
		_, stepErr := c.Status(ctx, working, head, wc.StatusOptions{Depth: svn.DepthInfinity, ShowUpdates: true}, func(*wc.Status) error { return nil })
		return stepErr
	})
	step("log", func(ctx context.Context) error {
		return c.Log(ctx, file, LogOptions{}, func(*svn.LogEntry) error { return nil })
	})
	step("list", func(ctx context.Context) error {
		return c.List(ctx, root, ListOptions{Depth: svn.DepthInfinity}, func(ListEntry) error { return nil })
	})
	step("cat", func(ctx context.Context) error {
		return c.Cat(ctx, file, io.Discard, CatOptions{InfoOptions: InfoOptions{Revision: head}})
	})
	step("blame", func(ctx context.Context) error {
		return c.Blame(ctx, file, BlameOptions{}, func(BlameLine) error { return nil })
	})
	step("export", func(ctx context.Context) error {
		_, stepErr := c.Export(ctx, root+"/trunk", filepath.Join(dir, "export"), ExportOptions{})
		return stepErr
	})
	step("import", func(ctx context.Context) error {
		_, stepErr := c.Import(ctx, filepath.Join(dir, "export"), root, "imported", ImportOptions{Depth: svn.DepthInfinity, RevisionProperties: svn.Props{"svn:log": []byte("m")}})
		return stepErr
	})
	step("copy URL", func(ctx context.Context) error {
		_, stepErr := c.CopyURL(ctx, root, root+"/trunk", "branch", 1, svn.NodeDir, svn.Props{"svn:log": []byte("m")})
		return stepErr
	})
	step("lock", func(ctx context.Context) error {
		_, stepErr := c.Lock(ctx, file, LockOptions{})
		return stepErr
	})
	step("unlock", func(ctx context.Context) error { return c.Unlock(ctx, file, false) })
	step("merge", func(ctx context.Context) error {
		if updateErr := update(ctx); updateErr != nil {
			return updateErr
		}
		return c.Merge(ctx, root+"/trunk", filepath.Join(working, "branch"), MergeOptions{})
	})
	step("switch", func(ctx context.Context) error {
		_, stepErr := c.Switch(ctx, filepath.Join(working, "imported"), root+"/ext", svn.InvalidRevnum, wc.UpdateOptions{Depth: svn.DepthInfinity, IgnoreAncestry: true})
		return stepErr
	})
	step("relocate", func(ctx context.Context) error { return c.Relocate(ctx, working, root) })

	// Reading a text base connects only if the working copy does not store it.
	write(file, "three\n")
	before := calls
	var base bytes.Buffer
	if err = c.Cat(ctx, file, &base, CatOptions{}); err != nil || base.String() != "two\n" {
		t.Fatalf("text base = %q, %v", &base, err)
	}
	if connected := calls != before; connected == storePristine {
		t.Errorf("reading a text base: connected = %t", connected)
	}

	refuse = true
	for name, run := range map[string]func(context.Context) error{
		"commit": commit, "update": update,
		"log": func(ctx context.Context) error {
			return c.Log(ctx, file, LogOptions{}, func(*svn.LogEntry) error { return nil })
		},
	} {
		if err = run(ctx); !errors.Is(err, refused) {
			t.Errorf("%s with a refusing dialer: %v", name, err)
		}
	}
}

func TestDialContextRefusedExternals(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(dir, "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root := repo.URL()
	if err = repo.Close(); err != nil {
		t.Fatal(err)
	}
	refused := map[string]error{"a.invalid:3690": errors.New("a refused"), "b.invalid:3690": errors.New("b refused"), "c.invalid:3690": errors.New("c refused")}
	c := New(&ra.Callbacks{DialContext: func(_ context.Context, _, address string) (net.Conn, error) { return nil, refused[address] }})
	working := filepath.Join(dir, "wc")
	if _, err = c.Checkout(ctx, root, working, svn.InvalidRevnum, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(working, "sub")
	if err = c.Mkdir(ctx, sub, false); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{working: "svn://a.invalid/r a\nsvn://b.invalid/r b\n", sub: "svn://c.invalid/r c\n"} {
		if err = c.SetProperty(ctx, name, "svn:externals", []byte(value), false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = c.Commit(ctx, working, wc.CommitOptions{Depth: svn.DepthInfinity, RevisionProperties: svn.Props{"svn:log": []byte("m")}}); err != nil {
		t.Fatal(err)
	}
	_, err = c.Export(ctx, root, filepath.Join(dir, "export"), ExportOptions{})
	if !errors.Is(err, svn.ErrCLErrorProcessingExternals) {
		t.Errorf("export: %v", err)
	}
	for address, cause := range refused {
		if !errors.Is(err, cause) {
			t.Errorf("export does not report the refusal of %s", address)
		}
	}
}
