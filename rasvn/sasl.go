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

const (
	// maxSASLAttempts bounds credential retries so a misbehaving server paired with
	// a non-exhausting provider cannot spin indefinitely.
	maxSASLAttempts       = 8
	maxSASLSteps          = 2
	maxSASLChallengeItems = 16
	maxSASLChallengeBytes = 64 << 10

	saslMechExternal  = "EXTERNAL"
	saslMechAnonymous = "ANONYMOUS"
	saslMechCRAMMD5   = "CRAM-MD5"
	saslMechPlain     = "PLAIN"
)

func (conn *connection) runSASL(ctx context.Context, mechanisms []string, serverRealm string) (resultErr error) {
	defer func() {
		if resultErr != nil {
			// Once the server advertises non-empty SASL mechanisms, it remains in
			// its auth loop until auth succeeds; close the stream on any failure so
			// later commands cannot be written into a desynchronized auth state.
			_ = conn.closeStream()
		}
	}()
	if conn.tunneled && slices.Contains(mechanisms, saslMechExternal) {
		_, err := conn.exchangeSASL(saslMechExternal, []byte{}, nil)
		return err
	}
	if slices.Contains(mechanisms, saslMechAnonymous) {
		_, err := conn.exchangeSASL(saslMechAnonymous, []byte{}, nil)
		return err
	}
	cram := slices.Contains(mechanisms, saslMechCRAMMD5)
	plain := conn.confidential && slices.Contains(mechanisms, saslMechPlain)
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
	if credentials == nil {
		return svn.NewError(svn.ErrRANotAuthorized, "Can't get password")
	}
	var rejected []*auth.Credentials
	for range maxSASLAttempts {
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
		if next == nil {
			return err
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
	var retry bool
	var err error
	defer func() {
		if (err != nil && !retry) || (conn.writer != nil && conn.writer.writer != nil && conn.writer.writer.Buffered() > 0) {
			// A failed SASL write/read can leave an incomplete frame on the
			// wire; close the stream before scrubbing pending bytes so a later
			// command cannot append to a desynchronized connection.
			_ = conn.closeStream()
		}
		conn.writer.scrubBuffer()
	}()
	if !cram {
		raw := make([]byte, 0, len(credentials.Username)+len(credentials.Password)+2)
		raw = append(raw, 0)
		raw = append(raw, credentials.Username...)
		raw = append(raw, 0)
		raw = append(raw, credentials.Password...)
		encoded := base64.StdEncoding.AppendEncode(nil, raw)
		clear(raw)
		defer clear(encoded)
		retry, err = conn.exchangeSASL(saslMechPlain, encoded, nil)
		return retry, err
	}
	retry, err = conn.exchangeSASL(saslMechCRAMMD5, nil, func(token []byte) []byte {
		key := []byte(credentials.Password)
		mac := hmac.New(md5.New, key)
		clear(key)
		_, _ = mac.Write(token)
		var sumBuf [md5.Size]byte
		var hexBuf [2 * md5.Size]byte
		hex.Encode(hexBuf[:], mac.Sum(sumBuf[:0]))
		reply := make([]byte, 0, len(credentials.Username)+1+len(hexBuf))
		reply = append(reply, credentials.Username...)
		reply = append(reply, ' ')
		reply = append(reply, hexBuf[:]...)
		clear(sumBuf[:])
		clear(hexBuf[:])
		return reply
	})
	return retry, err
}

func (conn *connection) credentials(ctx context.Context, baton *auth.Baton, realm string) (*auth.Credentials, error) {
	if conn.username != "" && conn.password != "" && (conn.authenticatedRealm == "" || conn.authenticatedRealm == realm) {
		return &auth.Credentials{Kind: auth.Simple, Realm: realm, Username: conn.username, Password: conn.password, MaySave: conn.authenticatedRealm == ""}, nil
	}
	credentials, err := baton.GetCredentials(ctx, auth.Simple, realm, conn.username)
	if err != nil {
		return nil, err
	}
	if credentials == nil {
		return nil, svn.ErrAuthnCredsUnavailable
	}
	conn.username, conn.password = credentials.Username, credentials.Password
	return credentials, nil
}

func credentialsExhausted(err error) bool {
	return errors.Is(err, svn.ErrAuthnNoProvider) || errors.Is(err, svn.ErrAuthnProvidersExhausted) || errors.Is(err, svn.ErrAuthnCredsUnavailable)
}

// Only an explicit server rejection permits a retry with new credentials.
func (conn *connection) exchangeSASL(mechanism string, initial []byte, challenge func([]byte) []byte) (bool, error) {
	var initialItems []Item
	if initial != nil {
		initialItems = append(initialItems, String(initial))
	}
	if err := conn.write(List(Word(mechanism), List(initialItems...))); err != nil {
		return false, err
	}
	for range maxSASLSteps {
		status, args, err := conn.readSASLChallenge()
		if err != nil {
			return false, err
		}
		switch {
		case status == wireStatusFailure && len(args) == 1:
			return true, svn.NewError(svn.ErrRANotAuthorized, "Authentication error from server: "+string(args[0].String))
		case status == wireStatusStep && challenge != nil && len(args) == 1:
			response := challenge(args[0].String)
			challenge = nil
			writeErr := conn.write(String(response))
			clear(response)
			if writeErr != nil {
				return false, writeErr
			}
		case status == wireStatusSuccess && challenge == nil && len(args) == 0:
			return false, nil
		default:
			return false, svn.NewError(svn.ErrRANotAuthorized, "Unexpected server response to authentication")
		}
	}
	return false, svn.NewError(svn.ErrRANotAuthorized, "Unexpected server response to authentication")
}

func (conn *connection) readSASLChallenge() (string, []Item, error) {
	item, err := conn.reader.DecodeLimited(maxSASLChallengeItems, maxSASLChallengeBytes)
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
