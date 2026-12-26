//go:build !gosvn_no_ssh

package rasvn

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	defaultSSHPort          = 22
	defaultSSHRemoteCommand = "svnserve -t"
	maxSSHPasswordRetries   = 3
	maxSSHIdentityKeyBytes  = 1 << 20 // bound identity key reads against corrupt/oversized files
)

// SSHTunnelOptions configures the built-in pure-Go SSHv2 transport for svn+ssh://.
type SSHTunnelOptions struct {
	// DialContext establishes the underlying network connection. Nil uses net.Dialer.
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)
	// HostKeyCallback overrides known_hosts and auth.Baton host-key checks when non-nil.
	HostKeyCallback ssh.HostKeyCallback
	// KnownHostsFiles overrides default ~/.ssh/known_hosts discovery when non-empty.
	KnownHostsFiles []string
	// IdentityFiles overrides default ~/.ssh/id_* private key discovery when non-empty.
	IdentityFiles []string
	// AuthMethods prepends custom SSH authentication methods when non-empty.
	AuthMethods []ssh.AuthMethod
	// DisableAgent skips querying SSH_AUTH_SOCK when true.
	DisableAgent bool
	// RemoteCommand overrides the remote command (default "svnserve -t").
	RemoteCommand string
	// Callbacks supplies auth.Baton credentials and interactive prompts.
	Callbacks *ra.Callbacks
}

// NewSSHTunnel returns an ra.TunnelFunc that runs svnserve -t over an in-process pure-Go SSHv2 session.
func NewSSHTunnel(options SSHTunnelOptions) ra.TunnelFunc {
	return func(ctx context.Context, _ string, username string, port int, host string) (io.ReadWriteCloser, error) {
		return dialSSHTunnel(ctx, host, port, username, "", false, options)
	}
}

func openDefaultSSHTunnel(ctx context.Context, _ bool, parsed *url.URL, username string, port int, callbacks *ra.Callbacks) (io.ReadWriteCloser, error) {
	urlPassword := ""
	hasURLPassword := false
	if parsed.User != nil {
		urlPassword, hasURLPassword = parsed.User.Password()
	}
	return dialSSHTunnel(ctx, parsed.Hostname(), port, username, urlPassword, hasURLPassword, SSHTunnelOptions{Callbacks: callbacks})
}

func dialSSHTunnel(ctx context.Context, host string, port int, username, urlPassword string, hasURLPassword bool, options SSHTunnelOptions) (io.ReadWriteCloser, error) {
	address, realm, err := resolveSSHTarget(host, port)
	if err != nil {
		return nil, err
	}
	sshUser, err := resolveSSHUsername(ctx, host, realm, username, options.Callbacks)
	if err != nil {
		return nil, err
	}
	hostKeyCallback, err := buildHostKeyCallback(ctx, realm, options)
	if err != nil {
		return nil, err
	}
	methods, state, cleanupAgent := buildSSHAuthMethods(ctx, realm, sshUser, urlPassword, hasURLPassword, options)
	defer cleanupAgent()
	if len(methods) == 0 {
		return nil, svn.NewError(svn.ErrRANotAuthorized, "no SSH authentication methods available for "+realm)
	}
	dialFn := options.DialContext
	if dialFn == nil {
		var dialer net.Dialer
		dialFn = dialer.DialContext
	}
	rawConn, err := dialFn(ctx, "tcp", address)
	if err != nil {
		return nil, normalizeSSHConnectError(ctx, err)
	}
	clientConfig := &ssh.ClientConfig{
		User:            sshUser,
		Auth:            methods,
		HostKeyCallback: hostKeyCallback,
	}
	return startSSHSession(ctx, rawConn, address, clientConfig, options, state)
}

func startSSHSession(ctx context.Context, rawConn net.Conn, address string, clientConfig *ssh.ClientConfig, options SSHTunnelOptions, state *sshAuthState) (io.ReadWriteCloser, error) {
	stop := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	defer stop()

	sshConn, chans, reqs, err := ssh.NewClientConn(rawConn, address, clientConfig)
	if err != nil {
		_ = rawConn.Close()
		return nil, normalizeSSHConnectError(ctx, err)
	}
	state.markAccepted(ctx)
	client := ssh.NewClient(sshConn, chans, reqs)
	session, err := client.NewSession()
	if err != nil {
		_ = client.Close()
		return nil, svn.Wrap(svn.ErrRACannotCreateTunnel, "open SSH session", err)
	}
	return startSSHCommand(session, client, options.RemoteCommand)
}

func startSSHCommand(session *ssh.Session, client *ssh.Client, remoteCommand string) (io.ReadWriteCloser, error) {
	if remoteCommand == "" {
		remoteCommand = defaultSSHRemoteCommand
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		_ = session.Close()
		_ = client.Close()
		return nil, svn.Wrap(svn.ErrRACannotCreateTunnel, "open SSH stdin", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = session.Close()
		_ = client.Close()
		return nil, svn.Wrap(svn.ErrRACannotCreateTunnel, "open SSH stdout", err)
	}
	stderr := &cappedBuffer{limit: maxTunnelStderrBytes}
	session.Stderr = stderr
	if err := session.Start(remoteCommand); err != nil {
		_ = stdin.Close()
		_ = session.Close()
		_ = client.Close()
		return nil, svn.Wrap(svn.ErrRACannotCreateTunnel, fmt.Sprintf("start remote %q", remoteCommand), err)
	}
	return &sshStream{Reader: stdout, stdin: stdin, session: session, client: client, stderr: stderr}, nil
}

func resolveSSHTarget(host string, port int) (string, string, error) {
	if host == "" {
		return "", "", svn.NewError(svn.ErrRAIllegalURL, "empty SSH host")
	}
	if port == 0 {
		port = defaultSSHPort
	}
	if port < minTCPPort || port > maxTCPPort {
		return "", "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid SSH port %d", port))
	}
	address := net.JoinHostPort(host, strconv.Itoa(port))
	return address, "<svn+ssh://" + address + ">", nil
}

func resolveSSHUsername(ctx context.Context, host, realm, explicit string, callbacks *ra.Callbacks) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if fromCallbacks := resolveCallbackUsername(ctx, host, realm, callbacks); fromCallbacks != "" {
		return fromCallbacks, nil
	}
	for _, envKey := range []string{"USER", "LOGNAME", "USERNAME"} {
		if value := os.Getenv(envKey); value != "" {
			return value, nil
		}
	}
	if current, err := user.Current(); err == nil && current.Username != "" {
		return current.Username, nil
	}
	return "", svn.NewError(svn.ErrAuthnNoProvider, "unable to determine SSH username for "+realm)
}

func resolveCallbackUsername(ctx context.Context, host, realm string, callbacks *ra.Callbacks) string {
	if callbacks == nil {
		return ""
	}
	if callbacks.Auth.DefaultUsername != "" {
		return callbacks.Auth.DefaultUsername
	}
	if callbacks.Config != nil {
		if configured := callbacks.Config.ServerOption(host, "username", ""); configured != "" {
			return configured
		}
	}
	creds, err := callbacks.Auth.GetCredentials(ctx, auth.Username, realm, "")
	if err == nil && creds != nil && creds.Username != "" {
		callbacks.Auth.Accepted(ctx, creds)
		return creds.Username
	}
	return ""
}

func buildHostKeyCallback(ctx context.Context, realm string, options SSHTunnelOptions) (ssh.HostKeyCallback, error) {
	if options.HostKeyCallback != nil {
		return options.HostKeyCallback, nil
	}
	files := discoverKnownHostsFiles(options.KnownHostsFiles)
	var khCallback ssh.HostKeyCallback
	if len(files) > 0 {
		var err error
		khCallback, err = knownhosts.New(files...)
		if err != nil {
			return nil, svn.Wrap(svn.ErrRACannotCreateTunnel, "parse known_hosts", err)
		}
	}
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		return verifySSHHostKey(ctx, khCallback, realm, hostname, remote, key, options.Callbacks)
	}, nil
}

func verifySSHHostKey(ctx context.Context, khCallback ssh.HostKeyCallback, realm, hostname string, remote net.Addr, key ssh.PublicKey, callbacks *ra.Callbacks) error {
	if khCallback != nil {
		err := khCallback(hostname, remote, key)
		if err == nil {
			return nil
		}
		if _, ok := errors.AsType[*knownhosts.RevokedError](err); ok {
			return svn.Wrap(svn.ErrRANotAuthorized, "SSH host key revoked for "+hostname, err)
		}
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) || len(keyErr.Want) > 0 {
			return svn.Wrap(svn.ErrRANotAuthorized, "SSH host key mismatch for "+hostname, err)
		}
	}
	return verifyUnknownHostKey(ctx, realm, key, callbacks)
}

func verifyUnknownHostKey(ctx context.Context, realm string, key ssh.PublicKey, callbacks *ra.Callbacks) error {
	fingerprint := ssh.FingerprintSHA256(key)
	if callbacks == nil {
		return svn.NewError(svn.ErrRANotAuthorized, fmt.Sprintf("unknown SSH host key for %s (%s)", realm, fingerprint))
	}
	encoded := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	matched, err := checkCachedSSHHostKey(ctx, realm, encoded, &callbacks.Auth)
	if err != nil || matched {
		return err
	}
	prompt := callbacks.Auth.Prompt.SSHServerTrust
	if prompt == nil {
		return svn.NewError(svn.ErrRANotAuthorized, fmt.Sprintf("unknown SSH host key for %s (%s)", realm, fingerprint))
	}
	creds, promptErr := prompt(ctx, realm, key.Type(), fingerprint, encoded, !callbacks.Auth.NoAuthCache)
	if promptErr != nil || creds == nil {
		if promptErr != nil {
			return svn.Wrap(svn.ErrRANotAuthorized, "SSH host key rejected for "+realm, promptErr)
		}
		return svn.NewError(svn.ErrRANotAuthorized, "SSH host key rejected for "+realm)
	}
	creds.Kind = auth.SSHServerTrust
	creds.Realm = realm
	creds.Certificate = encoded
	callbacks.Auth.Accepted(ctx, creds)
	return nil
}

func checkCachedSSHHostKey(ctx context.Context, realm, encoded string, baton *auth.Baton) (bool, error) {
	for _, provider := range baton.Providers {
		if provider == nil {
			continue
		}
		creds, err := provider.Get(ctx, auth.SSHServerTrust, realm, "")
		if errors.Is(err, svn.ErrAuthnCredsUnavailable) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read cached SSH host key: %w", err)
		}
		if creds == nil || creds.Certificate == "" {
			continue
		}
		cached := strings.TrimSpace(creds.Certificate)
		if subtle.ConstantTimeCompare([]byte(cached), []byte(encoded)) == 1 {
			return true, nil
		}
		return false, svn.NewError(svn.ErrRANotAuthorized, "cached SSH host key mismatch for "+realm)
	}
	return false, nil
}

func discoverKnownHostsFiles(explicit []string) []string {
	if len(explicit) > 0 {
		return filterReadableFiles(explicit)
	}
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".ssh", "known_hosts"),
			filepath.Join(home, ".ssh", "known_hosts2"),
		)
	}
	if runtime.GOOS != "windows" {
		candidates = append(candidates, "/etc/ssh/ssh_known_hosts", "/etc/ssh/ssh_known_hosts2")
	}
	return filterReadableFiles(candidates)
}

func filterReadableFiles(paths []string) []string {
	var existing []string
	for _, candidate := range paths {
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() {
			existing = append(existing, candidate)
		}
	}
	return existing
}

type sshAuthState struct {
	mu       sync.Mutex
	baton    *auth.Baton
	rejected []*auth.Credentials
	pending  *auth.Credentials
}

func (s *sshAuthState) nextPassword(ctx context.Context, realm, username string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baton == nil {
		return "", svn.ErrAuthnNoProvider
	}
	if s.pending != nil {
		s.rejected = append(s.rejected, s.pending)
		s.pending = nil
	}
	creds, err := s.baton.GetCredentialsAfter(ctx, auth.Simple, realm, username, s.rejected...)
	if err != nil {
		return "", fmt.Errorf("retrieve SSH password credentials: %w", err)
	}
	s.pending = creds
	return creds.Password, nil
}

func (s *sshAuthState) markAccepted(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baton != nil && s.pending != nil {
		s.baton.Accepted(ctx, s.pending)
		s.pending = nil
	}
}

func buildSSHAuthMethods(ctx context.Context, realm, username, urlPassword string, hasURLPassword bool, options SSHTunnelOptions) ([]ssh.AuthMethod, *sshAuthState, func()) {
	state := &sshAuthState{}
	if options.Callbacks != nil {
		state.baton = &options.Callbacks.Auth
	}
	methods := slices.Clone(options.AuthMethods)
	if hasURLPassword {
		methods = append(methods, ssh.Password(urlPassword))
	}
	cleanup := func() {}
	if !options.DisableAgent {
		methods, cleanup = appendSSHAgentMethod(ctx, methods)
	}
	if signers := loadSSHIdentitySigners(ctx, options.IdentityFiles, options.Callbacks); len(signers) > 0 {
		methods = append(methods, ssh.PublicKeys(signers...))
	}
	if options.Callbacks != nil {
		methods = append(methods,
			ssh.RetryableAuthMethod(ssh.PasswordCallback(func() (string, error) {
				return state.nextPassword(ctx, realm, username)
			}), maxSSHPasswordRetries),
			ssh.RetryableAuthMethod(ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
				return answerKeyboardInteractive(ctx, state, realm, username, questions)
			}), maxSSHPasswordRetries),
		)
	}
	return methods, state, cleanup
}

func answerKeyboardInteractive(ctx context.Context, state *sshAuthState, realm, username string, questions []string) ([]string, error) {
	if len(questions) == 0 {
		return nil, nil
	}
	password, err := state.nextPassword(ctx, realm, username)
	if err != nil {
		return nil, err
	}
	answers := make([]string, len(questions))
	for i := range answers {
		answers[i] = password
	}
	return answers, nil
}

func appendSSHAgentMethod(ctx context.Context, methods []ssh.AuthMethod) ([]ssh.AuthMethod, func()) {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" || runtime.GOOS == "windows" {
		return methods, func() {}
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", sock)
	if err != nil {
		return methods, func() {}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	ag := agent.NewClient(conn)
	signers, err := ag.Signers()
	stop()
	if err != nil || len(signers) == 0 || ctx.Err() != nil {
		_ = conn.Close()
		return methods, func() {}
	}
	return append(methods, ssh.PublicKeys(signers...)), func() { _ = conn.Close() }
}

func loadSSHIdentitySigners(ctx context.Context, explicit []string, callbacks *ra.Callbacks) []ssh.Signer {
	paths := explicit
	if len(paths) == 0 {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil
		}
		paths = []string{
			filepath.Join(home, ".ssh", "id_ed25519"),
			filepath.Join(home, ".ssh", "id_ecdsa"),
			filepath.Join(home, ".ssh", "id_rsa"),
		}
	}
	var signers []ssh.Signer
	for _, keyPath := range paths {
		if ctx.Err() != nil {
			break
		}
		signers = appendIdentitySigner(ctx, signers, keyPath, callbacks)
	}
	return signers
}

func appendIdentitySigner(ctx context.Context, signers []ssh.Signer, keyPath string, callbacks *ra.Callbacks) []ssh.Signer {
	f, err := os.Open(keyPath) //nolint:gosec // user-configured or default ~/.ssh identity file
	if err != nil {
		return signers
	}
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxSSHIdentityKeyBytes {
		_ = f.Close()
		return signers
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSSHIdentityKeyBytes))
	_ = f.Close()
	if err != nil {
		return signers
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err == nil {
		return append(signers, signer)
	}
	var missing *ssh.PassphraseMissingError
	if !errors.As(err, &missing) || callbacks == nil {
		return signers
	}
	creds, credErr := callbacks.Auth.GetCredentials(ctx, auth.SSLClientCertPassword, keyPath, "")
	if credErr != nil || creds == nil || creds.Password == "" {
		return signers
	}
	signer, err = ssh.ParsePrivateKeyWithPassphrase(raw, []byte(creds.Password))
	if err != nil {
		return signers
	}
	if creds.MaySave {
		callbacks.Auth.Accepted(ctx, &auth.Credentials{
			Kind:     auth.SSLClientCertPassword,
			Realm:    keyPath,
			Password: creds.Password,
			MaySave:  true,
		})
	}
	return append(signers, signer)
}

func normalizeSSHConnectError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if strings.Contains(err.Error(), "unable to authenticate") {
		return svn.Wrap(svn.ErrRANotAuthorized, "", err)
	}
	if errors.Is(err, svn.ErrRANotAuthorized) || errors.Is(err, svn.ErrRAIllegalURL) {
		return err
	}
	return svn.Wrap(svn.ErrRACannotCreateTunnel, "", err)
}

type sshStream struct {
	io.Reader
	stdin   io.WriteCloser
	session *ssh.Session
	client  *ssh.Client
	stderr  *cappedBuffer
	once    sync.Once
	err     error
}

func (s *sshStream) Write(p []byte) (int, error) {
	n, err := s.stdin.Write(p)
	if err != nil {
		return n, fmt.Errorf("write SSH tunnel: %w", err)
	}
	return n, nil
}

func (s *sshStream) Close() error {
	s.once.Do(func() {
		_ = s.stdin.Close()
		sessionErr := s.session.Close()
		if errors.Is(sessionErr, io.EOF) || errors.Is(sessionErr, net.ErrClosed) {
			sessionErr = nil
		}
		clientErr := s.client.Close()
		if errors.Is(clientErr, io.EOF) || errors.Is(clientErr, net.ErrClosed) {
			clientErr = nil
		}
		s.err = errors.Join(sessionErr, clientErr)
	})
	return s.err
}
