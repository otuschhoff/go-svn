package auth

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Kind identifies a Subversion credential type and its cache subdirectory.
type Kind string

// Credential kinds supported by the disk cache and prompts.
const (
	Simple                Kind = "svn.simple"
	Username              Kind = "svn.username"
	SSLServerTrust        Kind = "svn.ssl.server"
	SSHServerTrust        Kind = "svn.ssh.server"
	SSLClientCert         Kind = "svn.ssl.client-cert"
	SSLClientCertPassword Kind = "svn.ssl.client-passphrase" //nolint:gosec // Credential kind names, not secrets.
)

//nolint:gochecknoglobals // immutable list of all supported Subversion credential kinds
var allKinds = [...]Kind{Simple, Username, SSLServerTrust, SSHServerTrust, SSLClientCert, SSLClientCertPassword}

func (kind Kind) usesUsername() bool { return kind == Simple || kind == Username }

func (kind Kind) valid() bool { return slices.Contains(allKinds[:], kind) }

// Credentials holds authentication data for one realm.
type Credentials struct {
	Kind        Kind
	Realm       string
	Username    string
	Password    string
	Certificate string
	Failures    uint32
	MaySave     bool
}

// Provider looks up and stores credentials for a realm.
type Provider interface {
	Get(context.Context, Kind, string, string) (*Credentials, error)
	Save(context.Context, *Credentials) error
}

// Prompt supplies optional callbacks for requesting credentials and storage consent.
type Prompt struct {
	Simple                func(context.Context, string, string, bool) (*Credentials, error)
	Username              func(context.Context, string, string, bool) (*Credentials, error)
	SSLServerTrust        func(context.Context, string, uint32, string, bool) (*Credentials, error)
	SSHServerTrust        func(context.Context, string, string, string, string, bool) (*Credentials, error)
	SSLClientCert         func(context.Context, string, bool) (*Credentials, error)
	SSLClientCertPassword func(context.Context, string, bool) (*Credentials, error)
	AllowPlaintext        func(context.Context, string) (bool, error)
}

// PlaintextPolicy controls whether a secret may be cached in plaintext.
type PlaintextPolicy uint8

// Plaintext storage policies, from disabled to unconditional.
const (
	PlaintextNever PlaintextPolicy = iota
	PlaintextAsk
	PlaintextAlways
)

// SSL server certificate verification failure bitmasks (matching Subversion's SVN_AUTH_SSL_* flags).
const (
	SSLTrustNotYetValid uint32 = 1 << iota
	SSLTrustExpired
	SSLTrustCNMismatch
	SSLTrustUnknownCA
	SSLTrustOther uint32 = 0x40000000
)

// Baton combines ordered providers, prompts, defaults and storage policy.
type Baton struct {
	Providers      []Provider
	Prompt         Prompt
	StorePasswords bool
	StorePlaintext PlaintextPolicy
	// NoAuthCache prevents saving; as in svn, existing credentials remain readable.
	NoAuthCache bool
	// Deprecated: ignored. Disk providers must now be registered explicitly.
	DisableDiskCache bool
	// ScopedPrompts includes the svn:// endpoint in SASL prompt realms.
	ScopedPrompts    bool
	DefaultUsername  string
	DefaultPassword  *string
	serverUsername   string
	passphrasePolicy PlaintextPolicy
}

// GetCredentials tries configured providers before prompting for credentials.
func (baton *Baton) GetCredentials(ctx context.Context, kind Kind, realm, username string) (*Credentials, error) {
	return baton.GetCredentialsAfter(ctx, kind, realm, username)
}

// GetCredentialsAfter returns the next credential after rejected, skipping
// providers that return the same username and secret.
func (baton *Baton) GetCredentialsAfter(ctx context.Context, kind Kind, realm, username string, rejected ...*Credentials) (*Credentials, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if baton == nil {
		return nil, svn.NewError(svn.ErrAuthnNoProvider, string(kind))
	}
	if baton.DefaultUsername != "" && kind.usesUsername() {
		username = baton.DefaultUsername
	}
	if len(baton.Providers) == 0 && kind.usesUsername() && (baton.DefaultUsername != "" || baton.DefaultPassword != nil) {
		if c, _ := baton.defaults(nil, kind, realm, username); c != nil && !containsCredentials(rejected, c) {
			return c, nil
		}
	}
	credentials, username, err := baton.providerCredentials(ctx, kind, realm, username, rejected)
	if err != nil || credentials != nil {
		return credentials, err
	}
	credentials, err = baton.prompt(ctx, kind, realm, username)
	if err != nil {
		return nil, err
	}
	if credentials == nil {
		return nil, svn.NewError(svn.ErrAuthnProvidersExhausted, fmt.Sprintf("%s for %q", kind, realm))
	}
	credentials.Kind, credentials.Realm = kind, realm
	if containsCredentials(rejected, credentials) {
		return nil, svn.NewError(svn.ErrAuthnProvidersExhausted, fmt.Sprintf("%s for %q", kind, realm))
	}
	return credentials, nil
}

// A disk record without a usable secret can still supply a username for the next provider or prompt.
func (baton *Baton) providerCredentials(ctx context.Context, kind Kind, realm, username string, rejected []*Credentials) (*Credentials, string, error) {
	for _, provider := range baton.Providers {
		if err := ctx.Err(); err != nil {
			return nil, username, err
		}
		if provider == nil {
			continue
		}
		disk, isDisk := provider.(*DiskProvider)
		if isDisk && disk == nil {
			continue
		}
		var credentials *Credentials
		var err error
		if isDisk && kind.usesUsername() {
			credentials, username = baton.defaults(disk, kind, realm, username)
		} else {
			credentials, err = provider.Get(ctx, kind, realm, username)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, username, ctxErr
		}
		if err == nil && credentials != nil && !containsCredentials(rejected, credentials) {
			return credentials, username, nil
		}
		if err != nil && !errors.Is(err, svn.ErrAuthnCredsUnavailable) {
			return nil, username, fmt.Errorf("get %s credentials: %w", kind, err)
		}
	}
	return nil, username, nil
}

func sameCredentials(first, second *Credentials) bool {
	return first != nil && second != nil && first.Kind == second.Kind && first.Username == second.Username && first.Password == second.Password && first.Certificate == second.Certificate
}

func containsCredentials(credentials []*Credentials, candidate *Credentials) bool {
	return slices.ContainsFunc(credentials, func(item *Credentials) bool { return sameCredentials(item, candidate) })
}

// SaveCredentials tries providers in order, subject to the baton's storage policy.
func (baton *Baton) SaveCredentials(ctx context.Context, credentials *Credentials) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if baton == nil || credentials == nil || baton.NoAuthCache {
		return svn.ErrAuthnCredsNotSaved
	}
	if credentials.Kind != Simple && credentials.Kind != SSLClientCertPassword {
		return baton.save(ctx, credentials, true)
	}
	policy := baton.StorePlaintext
	if credentials.Kind == SSLClientCertPassword {
		policy = baton.passphrasePolicy
	} else if !baton.StorePasswords {
		policy = PlaintextNever
	}
	password := policy == PlaintextAlways
	if policy == PlaintextAsk && baton.Prompt.AllowPlaintext != nil {
		var err error
		password, err = baton.Prompt.AllowPlaintext(ctx, credentials.Realm)
		if err != nil {
			return err
		}
	}
	if !password && credentials.Kind == SSLClientCertPassword {
		return svn.ErrAuthnCredsNotSaved
	}
	return baton.save(ctx, credentials, password)
}

func (baton *Baton) save(ctx context.Context, credentials *Credentials, password bool) error {
	for _, provider := range baton.Providers {
		if err := ctx.Err(); err != nil {
			return err
		}
		stop, err := saveWithProvider(ctx, provider, credentials, password)
		if stop {
			return err
		}
		if err == nil {
			continue
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if !errors.Is(err, svn.ErrAuthnCredsNotSaved) && !errors.Is(err, svn.ErrAuthnCredsUnavailable) {
			return fmt.Errorf("save %s credentials: %w", credentials.Kind, err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
	return svn.ErrAuthnCredsNotSaved
}

// saveWithProvider invokes one provider; stop is true when Baton.save should return err immediately.
func saveWithProvider(ctx context.Context, provider Provider, credentials *Credentials, password bool) (bool, error) {
	if provider == nil {
		return false, nil
	}
	if disk, isDisk := provider.(*DiskProvider); isDisk {
		if disk == nil {
			return false, nil
		}
		err := disk.save(ctx, credentials, password)
		if err != nil {
			return false, err
		}
		if !password {
			return true, svn.ErrAuthnCredsNotSaved
		}
		return true, nil
	}
	if !password {
		return false, nil
	}
	err := provider.Save(ctx, credentials)
	return err == nil, err
}

func (baton *Baton) prompt(ctx context.Context, kind Kind, realm, username string) (*Credentials, error) {
	maySave := !baton.NoAuthCache
	switch kind {
	case Simple:
		if baton.Prompt.Simple != nil {
			return baton.Prompt.Simple(ctx, realm, username, maySave)
		}
	case Username:
		if baton.Prompt.Username != nil {
			return baton.Prompt.Username(ctx, realm, username, maySave)
		}
	case SSLServerTrust:
		if baton.Prompt.SSLServerTrust != nil {
			return baton.Prompt.SSLServerTrust(ctx, realm, 0, "", maySave)
		}
	case SSHServerTrust:
		if baton.Prompt.SSHServerTrust != nil {
			return baton.Prompt.SSHServerTrust(ctx, realm, "", "", "", maySave)
		}
	case SSLClientCert:
		if baton.Prompt.SSLClientCert != nil {
			return baton.Prompt.SSLClientCert(ctx, realm, maySave)
		}
	case SSLClientCertPassword:
		if baton.Prompt.SSLClientCertPassword != nil {
			return baton.Prompt.SSLClientCertPassword(ctx, realm, maySave)
		}
	}
	return nil, svn.NewError(svn.ErrAuthnNoProvider, string(kind))
}

const (
	authCacheDirMode   = 0o700
	authCacheFileMode  = 0o600
	authSimplePassType = "simple"
	maxAuthFileBytes   = 1 << 20 // bound disk auth cache reads against corrupt/oversized files
	failureBase        = 10
	failureBitSize     = 32

	propRealmString = "svn:realmstring"
	propUsername    = "username"
	propPassword    = "password"
	propPassType    = "passtype"
	propASCIICert   = "ascii_cert"
	propFailures    = "failures"
	propPublicKey   = "public_key"
	propCert        = "cert"
)

// DiskProvider reads and writes Subversion auth cache files.
type DiskProvider struct{ Directory string }

// NewDiskProvider uses directory as the root of the auth cache.
func NewDiskProvider(directory string) *DiskProvider { return &DiskProvider{Directory: directory} }

// Get reads a matching credential, rejecting unsupported password stores.
func (provider *DiskProvider) Get(ctx context.Context, kind Kind, realm, preferredUsername string) (*Credentials, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	properties, err := provider.read(kind, realm)
	if err != nil {
		return nil, err
	}
	credentials := &Credentials{Kind: kind, Realm: realm, Username: string(properties[propUsername])}
	if kind.usesUsername() && preferredUsername != "" && credentials.Username != preferredUsername {
		return nil, unavailable(kind, realm)
	}
	switch kind {
	case Username:
		// No secret to load.
	case Simple:
		if string(properties[propPassType]) != authSimplePassType || properties[propUsername] == nil || properties[propPassword] == nil {
			return nil, unavailable(kind, realm)
		}
		credentials.Password = string(properties[propPassword])
	case SSLServerTrust:
		if len(properties[propASCIICert]) == 0 {
			return nil, unavailable(kind, realm)
		}
		credentials.Certificate = string(properties[propASCIICert])
		failures, parseErr := strconv.ParseUint(string(properties[propFailures]), failureBase, failureBitSize)
		if parseErr != nil {
			return nil, unavailable(kind, realm)
		}
		credentials.Failures = uint32(failures)
	case SSHServerTrust:
		if len(properties[propPublicKey]) == 0 {
			return nil, unavailable(kind, realm)
		}
		credentials.Certificate = string(properties[propPublicKey])
	case SSLClientCert:
		if len(properties[propCert]) == 0 {
			return nil, unavailable(kind, realm)
		}
		credentials.Certificate = string(properties[propCert])
	case SSLClientCertPassword:
		if string(properties[propPassType]) != authSimplePassType || properties[propPassword] == nil {
			return nil, unavailable(kind, realm)
		}
		credentials.Password = string(properties[propPassword])
	default:
		return nil, unavailable(kind, realm)
	}
	return credentials, nil
}

// Save writes credentials directly, including any plaintext password.
func (provider *DiskProvider) Save(ctx context.Context, credentials *Credentials) error {
	return provider.save(ctx, credentials, true)
}

func (provider *DiskProvider) save(ctx context.Context, credentials *Credentials, password bool) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if provider == nil || provider.Directory == "" {
		return svn.ErrAuthnCredsNotSaved
	}
	if credentials == nil {
		return svn.NewError(svn.ErrAuthnCredsNotSaved, "nil credentials")
	}
	path, err := provider.cachePath(credentials.Kind, credentials.Realm)
	if err != nil {
		return err
	}
	properties := svn.Props{propRealmString: []byte(credentials.Realm)}
	switch credentials.Kind {
	case Simple:
		properties[propUsername] = []byte(credentials.Username)
		if !password {
			break
		}
		properties[propPassword] = []byte(credentials.Password)
		properties[propPassType] = []byte(authSimplePassType)
	case Username:
		properties[propUsername] = []byte(credentials.Username)
	case SSLServerTrust:
		properties[propASCIICert] = []byte(credentials.Certificate)
		properties[propFailures] = []byte(strconv.FormatUint(uint64(credentials.Failures), failureBase))
	case SSHServerTrust:
		properties[propPublicKey] = []byte(credentials.Certificate)
	case SSLClientCert:
		properties[propCert] = []byte(credentials.Certificate)
	case SSLClientCertPassword:
		properties[propPassword] = []byte(credentials.Password)
		properties[propPassType] = []byte(authSimplePassType)
	default:
		return unavailable(credentials.Kind, credentials.Realm)
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, authCacheDirMode); err != nil {
		return fmt.Errorf("create auth cache directory: %w", err)
	}
	temporary, err := os.CreateTemp(dir, ".auth-*")
	if err != nil {
		return fmt.Errorf("create temporary auth file: %w", err)
	}
	temporaryName := temporary.Name()
	defer func() { _ = os.Remove(temporaryName) }()
	if err = temporary.Chmod(authCacheFileMode); err == nil {
		err = hashfile.Write(temporary, properties)
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write temporary auth file: %w", err)
	}
	if err = svnio.RenameContext(ctx, temporaryName, path); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return err
		}
		return fmt.Errorf("replace auth cache file: %w", err)
	}
	return nil
}

// Clear removes a cached credential, ignoring missing entries.
func (provider *DiskProvider) Clear(kind Kind, realm string) error {
	path, err := provider.cachePath(kind, realm)
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove auth cache file: %w", err)
	}
	return nil
}

// CacheKey returns the Subversion cache filename for realm.
func CacheKey(realm string) string { sum := md5.Sum([]byte(realm)); return hex.EncodeToString(sum[:]) }

func (provider *DiskProvider) cachePath(kind Kind, realm string) (string, error) {
	if provider == nil || provider.Directory == "" || !kind.valid() {
		return "", unavailable(kind, realm)
	}
	return filepath.Join(provider.Directory, string(kind), CacheKey(realm)), nil
}

func unavailable(kind Kind, realm string) error {
	return svn.NewError(svn.ErrAuthnCredsUnavailable, fmt.Sprintf("%s for %q", kind, realm))
}
