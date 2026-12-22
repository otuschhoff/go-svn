package server_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

func configRepo(t *testing.T) *server.Location {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proj")
	r, err := repos.Create(t.Context(), path, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return &server.Location{Repository: r, ReposRoot: path}
}

func writeConfig(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRepoConfigAccess(t *testing.T) {
	loc := configRepo(t)
	conf := filepath.Join(loc.ReposRoot, "conf")
	path := filepath.Join(conf, "svnserve.conf")
	uuid, err := loc.Repository.UUID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(conf, "passwd"), "[users]\nalice = secret\n")
	writeConfig(t, filepath.Join(conf, "rules"), "[/]\n* = r\n")
	for _, tc := range []struct {
		name, text   string
		anon, auth   server.Access
		users, rules bool
		force        string
	}{
		{"missing", "", server.ReadAccess, server.WriteAccess, false, false, ""},
		{"empty", "", server.ReadAccess, server.WriteAccess, false, false, ""},
		{"groups_only", "[general]\ngroups-db = missing", server.ReadAccess, server.WriteAccess, false, false, ""},
		{"password", "[general]\npassword-db = passwd", server.ReadAccess, server.WriteAccess, true, false, ""},
		{"upper", "[general]\nauthz-db = rules\nforce-username-case = upper", server.ReadAccess, server.WriteAccess, false, true, "upper"},
		{"both", "[general]\npassword-db = passwd\nauthz-db = rules\nforce-username-case = lower", server.ReadAccess, server.WriteAccess, true, true, "lower"},
		{"invalid", "[general]\nauthz-db = rules\nforce-username-case = LOWER\nanon-access = READ\nauth-access = bogus", server.NoAccess, server.NoAccess, false, true, ""},
		{"none", "[general]\nanon-access = none\nauth-access = none\nforce-username-case = upper", server.NoAccess, server.NoAccess, false, false, ""},
		{"explicit", "[general]\nanon-access = write\nauth-access = read\n[sasl]\nuse-sasl = Off", server.WriteAccess, server.ReadAccess, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "missing" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeConfig(t, path, tc.text)
			}
			c, err := server.LoadRepoConfig(t.Context(), loc, "")
			if err != nil {
				t.Fatal(err)
			}
			if c.AnonAccess != tc.anon || c.AuthAccess != tc.auth || c.Realm != uuid || (c.Users != nil) != tc.users || (c.Authz != nil) != tc.rules || c.ForceUsernameCase != tc.force || c.UseSASL || c.HooksEnv != "" {
				t.Fatalf("got %+v, want %+v and realm %q", c, tc, uuid)
			}
		})
	}
}

func commitRules(t *testing.T, loc *server.Location) {
	t.Helper()
	ctx := t.Context()
	f, err := fs.Open(ctx, loc.ReposRoot)
	if err != nil {
		t.Fatal(err)
	}
	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{"/authz": "[/]\n@staff = rw\n", "/staff list": "[groups]\nstaff = alice\n"} {
		if err := root.MakeFile(ctx, path); err != nil {
			t.Fatal(err)
		}
		if err := root.ApplyText(ctx, path, strings.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
}

func TestRepoConfigSources(t *testing.T) {
	loc, other := configRepo(t), configRepo(t)
	commitRules(t, loc)
	commitRules(t, other)
	base := t.TempDir()
	path := filepath.Join(base, "global.conf")
	writeConfig(t, filepath.Join(base, "passwd"), "[users]\nalice = secret\n")
	writeConfig(t, filepath.Join(base, "rules"), "[/]\n@staff = rw\n")
	writeConfig(t, filepath.Join(base, "groups"), "[groups]\nstaff = alice\n")
	writeConfig(t, filepath.Join(loc.ReposRoot, "conf", "svnserve.conf"), "invalid")
	for _, tc := range []struct{ name, rules, groups string }{
		{"relative", "rules", "groups"},
		{"absolute", filepath.Join(base, "rules"), filepath.Join(base, "groups")},
		{"repository", "^/authz", "^/staff%20list"},
		{"file", loc.Repository.URL() + "/authz", other.Repository.URL() + "/staff%20list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeConfig(t, path, "[general]\nrealm = Test\npassword-db = passwd\nhooks-env = custom\nauthz-db = "+tc.rules+"\ngroups-db = "+tc.groups+"\n")
			c, err := server.LoadRepoConfig(t.Context(), loc, path)
			if err != nil {
				t.Fatal(err)
			}
			if c.Realm != "Test" || c.Users == nil || c.HooksEnv != filepath.Join(loc.ReposRoot, "conf", "custom") || c.Authz == nil || !c.Authz.Check("", "/", "alice", authz.Write) || c.Authz.Check("", "/", "", authz.Read) {
				t.Fatalf("unexpected settings: %+v", c)
			}
		})
	}
}

func TestRepoConfigDriveRelative(t *testing.T) {
	loc := configRepo(t)
	path := filepath.Join(loc.ReposRoot, "conf", "svnserve.conf")
	writeConfig(t, path, "[general]\nauthz-db = ^/C:x\n")
	_, err := server.LoadRepoConfig(t.Context(), loc, "")
	if !errors.Is(err, svn.ErrAuthzInvalidConfig) || errors.Is(err, svn.ErrBadFilename) != (runtime.GOOS == "windows") {
		t.Fatalf("authz-db ^/C:x: %v", err)
	}
}

func TestRepoConfigPasswordPermission(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 does not reliably deny reads on Windows or as root")
	}
	loc := configRepo(t)
	conf := filepath.Join(loc.ReposRoot, "conf")
	writeConfig(t, filepath.Join(conf, "svnserve.conf"), "[general]\nanon-access = none\npassword-db = passwd")
	path := filepath.Join(conf, "passwd")
	writeConfig(t, path, "[users]\nalice = secret\n")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); !errors.Is(err, os.ErrPermission) { //nolint:gosec // probe the chmod-denied password fixture in the temporary repository
		t.Fatalf("expected permission denied, got %v", err)
	}
	c, err := server.LoadRepoConfig(t.Context(), loc, "")
	if err != nil || c.Users != nil || c.AnonAccess != server.NoAccess {
		t.Fatalf("got %+v, %v", c, err)
	}
}

func TestRepoConfigErrors(t *testing.T) {
	loc := configRepo(t)
	conf := filepath.Join(loc.ReposRoot, "conf")
	writeConfig(t, filepath.Join(conf, "bad"), "[users]\nalice = topsecret\n;topsecret")
	writeConfig(t, filepath.Join(conf, "rules"), "[/]\n* = r\n")
	for _, tc := range []struct {
		name, text string
		code       error
	}{
		{"global", "", os.ErrNotExist},
		{"config", ";topsecret", svn.ErrMalformedFile},
		{"password_missing", "password-db = missing", svn.ErrAuthnFailed},
		{"password_directory", "password-db = .", svn.ErrAuthnFailed},
		{"password_parse", "password-db = bad", svn.ErrAuthnFailed},
		{"rules_missing", "authz-db = missing", svn.ErrAuthzInvalidConfig},
		{"rules_directory", "authz-db = .", svn.ErrAuthzInvalidConfig},
		{"rules_parse", "authz-db = bad", svn.ErrAuthzInvalidConfig},
		{"groups_missing", "authz-db = rules\ngroups-db = missing", svn.ErrAuthzInvalidConfig},
		{"groups_parse", "authz-db = rules\ngroups-db = bad", svn.ErrAuthzInvalidConfig},
		{"url", "authz-db = https://example.com/authz", svn.ErrAuthzInvalidConfig},
		{"unversioned", "authz-db = " + loc.Repository.URL() + "/conf/rules", svn.ErrAuthzInvalidConfig},
		{"missing_head", "authz-db = ^/missing", svn.ErrAuthzInvalidConfig},
		{"boolean", "[sasl]\nuse-sasl = maybe", svn.ErrBadConfigValue},
		{"sasl", "[sasl]\nuse-sasl = true", svn.ErrBadConfigValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(conf, "svnserve.conf")
			if tc.name == "global" {
				path = filepath.Join(conf, "missing")
			} else {
				writeConfig(t, path, "[general]\n"+tc.text)
			}
			c, err := server.LoadRepoConfig(t.Context(), loc, path)
			if c != nil || !errors.Is(err, tc.code) || strings.Contains(err.Error(), "topsecret") {
				t.Fatalf("got %+v, %v", c, err)
			}
			switch tc.name {
			case "password_missing", "rules_missing", "groups_missing":
				if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), filepath.Join(conf, "missing")) {
					t.Fatalf("lost missing file cause or path: %v", err)
				}
			case "config":
				if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "invalid comment line") {
					t.Fatalf("lost config diagnostic: %v", err)
				}
			case "password_parse", "rules_parse", "groups_parse":
				if !strings.Contains(err.Error(), filepath.Join(conf, "bad")) {
					t.Fatalf("lost parse path: %v", err)
				}
				if tc.name == "password_parse" && !strings.Contains(err.Error(), "cannot read svnserve password database") {
					t.Fatalf("lost sanitized password diagnostic: %v", err)
				}
			case "url":
				if !errors.Is(err, svn.ErrBadURL) || !strings.Contains(err.Error(), "https://example.com/authz") {
					t.Fatalf("lost URL diagnostic: %v", err)
				}
			}
			if tc.name == "sasl" && err.Error() != "SASL requested but not compiled in; set 'use-sasl' to 'false' or recompile svnserve with SASL support" {
				t.Fatal(err)
			}
		})
	}
}

func TestRepoConfigOracle(t *testing.T) {
	cli := testutil.RequireTool(t, "svn", "")
	daemon := testutil.RequireTool(t, "svnserve", "")
	for _, tc := range []struct {
		name, options  string
		login, allowed bool
	}{
		{"default", "", false, true},
		{"read", "anon-access = read", false, true},
		{"none", "anon-access = none", false, false},
		{"user", "anon-access = none\npassword-db = passwd", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc := configRepo(t)
			conf := filepath.Join(loc.ReposRoot, "conf")
			writeConfig(t, filepath.Join(conf, "svnserve.conf"), "[general]\n"+tc.options+"\n")
			writeConfig(t, filepath.Join(conf, "passwd"), "[users]\nalice = secret\n")
			c, err := server.LoadRepoConfig(t.Context(), loc, "")
			if err != nil {
				t.Fatal(err)
			}
			allowed := c.AnonAccess >= server.ReadAccess || (tc.login && c.Users != nil && c.AuthAccess >= server.ReadAccess)
			if allowed != tc.allowed {
				t.Fatalf("Go settings allow listing: %t, want %t", allowed, tc.allowed)
			}
			s := servers.StartSvnserve(t, filepath.Dir(loc.ReposRoot), servers.SvnserveOptions{Path: daemon})
			defer s.Close()
			args := []string{"ls", "--non-interactive", "--no-auth-cache", "--config-dir", t.TempDir(), s.URL + "proj"}
			if tc.login {
				args = append(args, "--username", "alice", "--password", "secret")
			}
			out, err := exec.CommandContext(t.Context(), cli, args...).CombinedOutput() //nolint:gosec // RequireTool resolves svn for the local fixture query
			if (err == nil) != allowed || (err != nil && !strings.Contains(string(out), "E170001")) {
				t.Fatalf("svn ls: %v: %s", err, out)
			}
		})
	}
}
