package svnproto

import (
	"context"
	"os"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/userdb"
	"github.com/otuschhoff/go-svn/svn"
)

// serve.c (1.15.0): send_mechs, internal_auth_request and auth. Advertise
// once; a rejected attempt starts again at mechanism selection.
func (c *connection) authRequest(required server.Access, needsUsername bool) error {
	var mechs []rasvn.Item
	if !needsUsername && c.cfg.AnonAccess >= required {
		mechs = append(mechs, rasvn.Word("ANONYMOUS"))
	}
	if c.tunnelUser != "" && c.cfg.AuthAccess >= required {
		mechs = append(mechs, rasvn.Word("EXTERNAL"))
	}
	if c.cfg.Users != nil && c.cfg.AuthAccess >= required {
		mechs = append(mechs, rasvn.Word("CRAM-MD5"))
	}
	if len(mechs) == 0 {
		return c.reject(svn.NewError(svn.ErrRANotAuthorized, "No access allowed to this repository"))
	}
	if err := c.reply("w(lc)", "success", mechs, c.cfg.Realm); err != nil {
		return err
	}
	for attempts := 0; c.maxAuthAttempts <= 0 || attempts < c.maxAuthAttempts; attempts++ {
		user, accepted, err := c.authAttempt(mechs)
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

func (c *connection) authAttempt(mechs []rasvn.Item) (string, bool, error) {
	var mech, token string
	if err := c.read("w(?c)", &mech, &token); err != nil {
		return "", false, err
	}
	for _, offered := range mechs {
		if offered.Word != mech {
			continue
		}
		switch mech {
		case "ANONYMOUS":
			return "", true, nil
		case "EXTERNAL":
			if token != "" && token != c.tunnelUser {
				return "", false, c.reply("w(c)", "failure", "Requested username does not match")
			}
			return c.tunnelUser, true, nil
		case "CRAM-MD5":
			return c.cram()
		}
	}
	return "", false, c.reply("w(c)", "failure", "Must authenticate with listed mechanism")
}

// libsvn_ra_svn/cram.c: svn_ra_svn_cram_server. The response is a bare
// string, not a tuple. Only transport errors end the authentication loop.
func (c *connection) cram() (string, bool, error) {
	const internal = "Internal server error in authentication"
	host, err := os.Hostname()
	if err != nil {
		return "", false, c.reply("w(c)", "failure", internal)
	}
	challenge, err := userdb.Challenge(host)
	if err != nil {
		return "", false, c.reply("w(c)", "failure", internal)
	}
	if replyErr := c.reply("w(c)", "step", challenge); replyErr != nil {
		return "", false, replyErr
	}
	item, err := c.reader.DecodeLimited(maxControlItems, maxControlBytes)
	if err != nil || item.Kind != rasvn.StringKind {
		// A non-string response restarts selection without a failure tuple.
		return "", false, errctx.Wrap("read CRAM-MD5 response", err)
	}
	user, failure := c.cfg.Users.VerifyCRAMResponse(challenge, string(item.String))
	if failure != "" {
		return "", false, c.reply("w(c)", "failure", failure)
	}
	return user, user != "", nil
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
	if authRequestErr := c.authRequest(required, true); authRequestErr != nil {
		return authRequestErr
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
