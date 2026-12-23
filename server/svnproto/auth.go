package svnproto

import (
	"context"
	"os"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/userdb"
	"github.com/otuschhoff/go-svn/svn"
)

type mechanisms struct{ anonymous, external, cram bool }

func (m mechanisms) items() []rasvn.Item {
	var items []rasvn.Item
	if m.anonymous {
		items = append(items, rasvn.Word("ANONYMOUS"))
	}
	if m.external {
		items = append(items, rasvn.Word("EXTERNAL"))
	}
	if m.cram {
		items = append(items, rasvn.Word("CRAM-MD5"))
	}
	return items
}

// serve.c (1.15.0): send_mechs, internal_auth_request and auth. Advertise
// once; a rejected attempt starts again at mechanism selection.
func (c *connection) authRequest(required server.Access, needsUsername bool) error {
	offered := mechanisms{
		anonymous: !needsUsername && c.cfg.AnonAccess >= required,
		external:  c.tunnelUser != "" && c.cfg.AuthAccess >= required,
		cram:      c.cfg.Users != nil && c.cfg.AuthAccess >= required,
	}
	if offered == (mechanisms{}) {
		return c.reject(svn.NewError(svn.ErrRANotAuthorized, "No access allowed to this repository"))
	}
	if err := c.reply("w(lc)", "success", offered.items(), c.cfg.Realm); err != nil {
		return err
	}
	for attempts := 0; c.maxAuthAttempts <= 0 || attempts < c.maxAuthAttempts; attempts++ {
		user, accepted, err := c.authAttempt(offered)
		if err != nil {
			return err
		}
		if !accepted {
			continue
		}
		// create_fs_access and commit use the original name, not authz_user.
		c.user = user
		c.allowed = permissions(c.cfg, c.repo, user)
		c.session.SetUser(user)
		c.session.SetAuthz(c.allowed)
		return c.reply("w()", "success")
	}
	return svn.ErrAuthnFailed
}

// authAttempt reads one mechanism choice and reports a rejection to the client.
func (c *connection) authAttempt(offered mechanisms) (string, bool, error) {
	var mech, token string
	if err := c.read("w(?c)", &mech, &token); err != nil {
		return "", false, err
	}
	user, failure, err := c.authenticate(offered, mech, token)
	if err != nil {
		return "", false, err
	}
	if failure != "" {
		return "", false, c.reply("w(c)", "failure", failure)
	}
	if user == "" && mech == "CRAM-MD5" {
		return "", false, nil // Non-string response: no failure tuple (cram.c).
	}
	return user, true, nil
}

// authenticate returns the user selected by one attempt, empty for anonymous access, or the
// failure to report. Only transport errors are returned as errors.
func (c *connection) authenticate(offered mechanisms, mech, token string) (string, string, error) {
	switch {
	case offered.external && mech == "EXTERNAL":
		if token != "" && token != c.tunnelUser {
			return "", "Requested username does not match", nil
		}
		return c.tunnelUser, "", nil
	case offered.anonymous && mech == "ANONYMOUS":
		return "", "", nil
	case offered.cram && mech == "CRAM-MD5":
		return c.cram()
	default:
		return "", "Must authenticate with listed mechanism", nil
	}
}

// libsvn_ra_svn/cram.c: svn_ra_svn_cram_server. The response is a bare
// string, not a tuple. Only transport errors end the authentication loop.
func (c *connection) cram() (string, string, error) {
	const internal = "Internal server error in authentication"
	host, err := os.Hostname()
	if err != nil {
		return "", internal, nil //nolint:nilerr // The client sees only the fixed failure text.
	}
	challenge, err := userdb.Challenge(host)
	if err != nil {
		return "", internal, nil //nolint:nilerr // The client sees only the fixed failure text.
	}
	if err = c.reply("w(c)", "step", challenge); err != nil {
		return "", "", err
	}
	item, err := c.reader.DecodeLimited(maxControlItems, maxControlBytes)
	if err != nil || item.Kind != rasvn.StringKind {
		return "", "", err
	}
	user, failure := c.cfg.Users.VerifyCRAMResponse(challenge, string(item.String))
	return user, failure, nil
}

// serve.c: trivial_auth_request.
func (c *connection) trivialAuthRequest() error {
	return c.reply("w(()c)", "success", "")
}

// serve.c: must_have_access. Handlers call this instead of trivialAuthRequest
// BEFORE invoking ralocal. Retry only the access check, never a session operation
// that may already have side effects. Path is an absolute fspath or "" for
// access anywhere. Return errors to commands, which frames command denials.
func (c *connection) mustHaveAccess(ctx context.Context, path string, write, needsUsername bool) error {
	ok, err := c.allowed(ctx, path, write, false)
	if err != nil {
		return err
	}
	if ok && (!needsUsername || c.user != "") {
		return c.trivialAuthRequest()
	}
	required := server.ReadAccess
	if write {
		required = server.WriteAccess
	}
	if c.user != "" || c.cfg.AuthAccess < required || (c.tunnelUser == "" && c.cfg.Users == nil) {
		return svn.ErrRANotAuthorized
	}
	if err = c.authRequest(required, true); err != nil {
		return err
	}
	ok, err = c.allowed(ctx, path, write, false)
	if err != nil {
		return err
	}
	if !ok {
		return svn.ErrRANotAuthorized
	}
	return nil
}
