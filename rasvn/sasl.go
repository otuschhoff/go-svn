package rasvn

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/svn"
)

// maxSASLAttempts bounds credential retries so a misbehaving server paired with
// a non-exhausting provider cannot spin indefinitely.
const maxSASLAttempts = 8

func (conn *connection) runSASL(ctx context.Context, mechanisms []string, serverRealm string) error {
	if conn.tunneled && slices.Contains(mechanisms, "EXTERNAL") {
		_, err := conn.exchangeSASL("EXTERNAL", []byte{}, nil)
		return err
	}
	if slices.Contains(mechanisms, "ANONYMOUS") {
		_, err := conn.exchangeSASL("ANONYMOUS", []byte{}, nil)
		return err
	}
	cram := slices.Contains(mechanisms, "CRAM-MD5")
	plain := conn.confidential && slices.Contains(mechanisms, "PLAIN")
	if !cram && !plain {
		return svn.ErrRASvnNoMechanisms
	}
	return conn.authenticateWithPassword(ctx, serverRealm, cram)
}

func (conn *connection) authenticateWithPassword(ctx context.Context, serverRealm string, cram bool) error {
	baton := conn.authBaton(serverRealm)
	realm := conn.realmPrefix + serverRealm
	credentials, err := conn.credentials(ctx, &baton, realm)
	if credentialsExhausted(err) {
		return svn.Wrap(svn.ErrRANotAuthorized, "Can't get password", err)
	}
	if err != nil {
		return err
	}
	var rejected []*auth.Credentials
	for attempt := 0; attempt < maxSASLAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		retry, err := conn.exchangeCredentials(cram, credentials)
		if err == nil {
			baton.Accepted(ctx, credentials)
			conn.authenticatedRealm = realm
		}
		if !retry {
			return err
		}
		rejected = append(rejected, credentials)
		next, nextErr := baton.GetCredentialsAfter(ctx, auth.Simple, realm, credentials.Username, rejected...)
		if credentialsExhausted(nextErr) {
			return err
		}
		if nextErr != nil {
			return nextErr
		}
		credentials = next
		conn.username, conn.password = credentials.Username, credentials.Password
	}
	return svn.NewError(svn.ErrRANotAuthorized, "too many SASL authentication attempts")
}

func (conn *connection) authBaton(serverRealm string) auth.Baton {
	// Scope provider lookups and saves, but keep custom prompts on the raw realm.
	baton := conn.callbacks.Auth
	if prompt := baton.Prompt.Simple; prompt != nil && !baton.ScopedPrompts {
		baton.Prompt.Simple = func(ctx context.Context, _ string, username string, maySave bool) (*auth.Credentials, error) {
			return prompt(ctx, serverRealm, username, maySave)
		}
	}
	if allow := baton.Prompt.AllowPlaintext; allow != nil && !baton.ScopedPrompts {
		baton.Prompt.AllowPlaintext = func(ctx context.Context, _ string) (bool, error) {
			return allow(ctx, serverRealm)
		}
	}
	return baton
}

func (conn *connection) exchangeCredentials(cram bool, credentials *auth.Credentials) (bool, error) {
	if !cram {
		token := "\x00" + credentials.Username + "\x00" + credentials.Password
		return conn.exchangeSASL("PLAIN", []byte(base64.StdEncoding.EncodeToString([]byte(token))), nil)
	}
	return conn.exchangeSASL("CRAM-MD5", nil, func(token []byte) string {
		mac := hmac.New(md5.New, []byte(credentials.Password))
		_, _ = mac.Write(token)
		return credentials.Username + " " + hex.EncodeToString(mac.Sum(nil))
	})
}

func (conn *connection) credentials(ctx context.Context, baton *auth.Baton, realm string) (*auth.Credentials, error) {
	if conn.username != "" && conn.password != "" && (conn.authenticatedRealm == "" || conn.authenticatedRealm == realm) {
		return &auth.Credentials{Kind: auth.Simple, Realm: realm, Username: conn.username, Password: conn.password, MaySave: conn.authenticatedRealm == ""}, nil
	}
	credentials, err := baton.GetCredentials(ctx, auth.Simple, realm, conn.username)
	if err != nil {
		return nil, err
	}
	conn.username, conn.password = credentials.Username, credentials.Password
	return credentials, nil
}

func credentialsExhausted(err error) bool {
	return errors.Is(err, svn.ErrAuthnNoProvider) || errors.Is(err, svn.ErrAuthnProvidersExhausted) || errors.Is(err, svn.ErrAuthnCredsUnavailable)
}

// Only an explicit server rejection permits a retry with new credentials.
func (conn *connection) exchangeSASL(mechanism string, initial []byte, challenge func([]byte) string) (bool, error) {
	var initialItems []Item
	if initial != nil {
		initialItems = append(initialItems, String(initial))
	}
	if err := conn.write(List(Word(mechanism), List(initialItems...))); err != nil {
		return false, err
	}
	for {
		status, args, err := conn.readSASLChallenge()
		if err != nil {
			return false, err
		}
		switch {
		case status == "failure" && len(args) == 1:
			return true, svn.NewError(svn.ErrRANotAuthorized, "Authentication error from server: "+string(args[0].String))
		case status == "step" && challenge != nil && len(args) == 1:
			response := challenge(args[0].String)
			challenge = nil
			if err := conn.write(String([]byte(response))); err != nil {
				return false, err
			}
		case status == "success" && challenge == nil && len(args) == 0:
			return false, nil
		default:
			return false, svn.NewError(svn.ErrRANotAuthorized, "Unexpected server response to authentication")
		}
	}
}

func (conn *connection) readSASLChallenge() (string, []Item, error) {
	item, err := conn.reader.Decode()
	if err != nil {
		return "", nil, err
	}
	if item.Kind != ListKind || len(item.List) != 2 || item.List[0].Kind != WordKind || item.List[1].Kind != ListKind {
		return "", nil, malformed("invalid SASL challenge")
	}
	args := item.List[1].List
	if len(args) > 1 || (len(args) == 1 && args[0].Kind != StringKind) {
		return "", nil, malformed("invalid SASL argument")
	}
	return item.List[0].Word, args, nil
}
