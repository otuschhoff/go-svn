package auth

import (
	"cmp"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	cfgSectionAuth         = "auth"
	cfgStorePasswords      = "store-passwords"
	cfgStoreAuthCreds      = "store-auth-creds" //nolint:gosec // Subversion config key name, not a secret.
	cfgStorePlaintext      = "store-plaintext-passwords"
	cfgStoreSSLCertPP      = "store-ssl-client-cert-pp"
	cfgStoreSSLCertPPPlain = "store-ssl-client-cert-pp-plaintext"
	cfgUsername            = "username"
	policyAsk              = "ask"
	authCacheKeyHexLen     = md5.Size * 2
)

var (
	errAuthFileNotRegular = errors.New("auth cache entry is not a regular file")
	errAuthFileTooLarge   = errors.New("auth cache file exceeds size limit")

	//nolint:gochecknoglobals // cached OS user lookup for fallback SVN username
	cachedCurrentUser = sync.OnceValues(user.Current)
)

// NewCommandLineBaton opts into the auth cache of a config.Load directory.
// NoAuthCache disables writes, not reads. Set Prompt for interactive use;
// ra.Open applies the config's per-server storage policy via ForSession.
func NewCommandLineBaton(cfg *config.Config, noAuthCache bool) Baton {
	b := Baton{NoAuthCache: noAuthCache, StorePasswords: true, StorePlaintext: PlaintextAsk}
	if cfg != nil && cfg.Directory() != "" {
		b.Providers = []Provider{NewDiskProvider(filepath.Join(cfg.Directory(), cfgSectionAuth))}
	}
	return b
}

// ForSession applies libsvn_subr/auth.c's per-server policy to a copy.
func (b Baton) ForSession(cfg *config.Config, host string) (Baton, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	for _, opt := range [...]string{cfgStorePasswords, cfgStoreAuthCreds} {
		enabled, err := cfg.GetBool(cfgSectionAuth, opt, true)
		if err != nil {
			return b, fmt.Errorf("auth option %s: %w", opt, err)
		}
		server, err := config.ParseBool(cfg.ServerOption(host, opt, ""), true)
		if err != nil {
			return b, fmt.Errorf("server option %s: %w", opt, err)
		}
		if enabled && server {
			continue
		}
		if opt == cfgStorePasswords {
			b.StorePasswords = false
		} else {
			b.NoAuthCache = true
		}
	}
	b.serverUsername = cfg.ServerOption(host, cfgUsername, "")
	var err error
	b.StorePlaintext, err = plaintextPolicy(cfg.ServerOption(host, cfgStorePlaintext, ""), b.StorePlaintext)
	if err != nil {
		return b, err
	}
	enabled, err := config.ParseBool(cfg.ServerOption(host, cfgStoreSSLCertPP, ""), true)
	if err != nil {
		return b, fmt.Errorf("server option %s: %w", cfgStoreSSLCertPP, err)
	}
	b.passphrasePolicy = PlaintextNever
	if enabled {
		b.passphrasePolicy, err = plaintextPolicy(cfg.ServerOption(host, cfgStoreSSLCertPPPlain, ""), PlaintextAsk)
	}
	return b, err
}

func plaintextPolicy(value string, fallback PlaintextPolicy) (PlaintextPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return fallback, nil
	case policyAsk:
		return PlaintextAsk, nil
	}
	yes, err := config.ParseBool(value, false)
	if err != nil {
		return PlaintextNever, fmt.Errorf("plaintext storage policy: %w", err)
	}
	if yes {
		return PlaintextAlways, nil
	}
	return PlaintextNever, nil
}

// Username-only records supply a prompt default, never an empty password.
func (b *Baton) defaults(d *DiskProvider, kind Kind, realm, name string) (*Credentials, string) {
	var p svn.Props
	if d != nil {
		p, _ = d.read(kind, realm)
	}
	cached := string(p[propUsername])
	supplied := name != ""
	name = cmp.Or(name, cached)
	if kind == Simple {
		name = cmp.Or(name, b.serverUsername)
	}
	useCurrent := kind == Username && b.Prompt.Username == nil ||
		kind == Simple && b.DefaultPassword != nil
	if name == "" && useCurrent {
		if current, err := cachedCurrentUser(); err == nil && current != nil {
			name = current.Username
		}
	}
	if name == "" {
		return nil, name
	}
	c := &Credentials{Kind: kind, Realm: realm, Username: name}
	if kind == Username {
		c.MaySave = supplied
		return c, name
	}
	hasCachedPassword := name == cached && string(p[propPassType]) == authSimplePassType && p[propPassword] != nil
	switch {
	case b.DefaultPassword != nil:
		c.Password = *b.DefaultPassword
		c.MaySave = name != cached || hasCachedPassword && c.Password != string(p[propPassword])
	case hasCachedPassword:
		c.Password = string(p[propPassword])
	default:
		return nil, name
	}
	return c, name
}

// Accepted is called only after successful authentication. Cache I/O is
// best-effort, as in the Subversion file providers.
func (b *Baton) Accepted(ctx context.Context, c *Credentials) {
	if b != nil && c != nil && c.MaySave {
		_ = b.SaveCredentials(ctx, c)
	}
}

// CacheEntry contains only non-secret metadata for auth listings.
type CacheEntry struct {
	Kind                          Kind
	Realm, Username, PasswordType string
	HasPassword                   bool
}

// List includes platform keyring references without trying to decrypt them.
func (d *DiskProvider) List(ctx context.Context) ([]CacheEntry, error) {
	var result []CacheEntry
	err := d.Walk(ctx, func(kind Kind, realm string, p svn.Props) error {
		result = append(result, CacheEntry{Kind: kind, Realm: realm, Username: string(p[propUsername]), PasswordType: string(p[propPassType]), HasPassword: p[propPassword] != nil})
		return nil
	})
	return result, err
}

// Walk visits validated disk records. Values may include plaintext secrets.
func (d *DiskProvider) Walk(ctx context.Context, visit func(Kind, string, svn.Props) error) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if d == nil || d.Directory == "" || visit == nil {
		return nil
	}
	for _, kind := range allKinds {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := d.walkKind(ctx, kind, visit); err != nil {
			return err
		}
	}
	return nil
}

func (d *DiskProvider) walkKind(ctx context.Context, kind Kind, visit func(Kind, string, svn.Props) error) error {
	dir := filepath.Join(d.Directory, string(kind))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list auth cache: %w", err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() || len(entry.Name()) != authCacheKeyHexLen {
			continue
		}
		p, err := readAuthFile(filepath.Join(dir, entry.Name()))
		realm := string(p[propRealmString])
		if err != nil || realm == "" || CacheKey(realm) != entry.Name() {
			continue
		}
		if err := visit(kind, realm, p); err != nil {
			return err
		}
	}
	return nil
}

func readAuthFile(path string) (svn.Props, error) {
	f, err := os.Open(path) //nolint:gosec // The path is below the configured auth cache directory.
	if err != nil {
		return nil, fmt.Errorf("open auth cache file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat auth cache file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errAuthFileNotRegular
	}
	if info.Size() > maxAuthFileBytes {
		return nil, errAuthFileTooLarge
	}
	p, err := hashfile.Read(io.LimitReader(f, maxAuthFileBytes))
	if err != nil {
		return nil, fmt.Errorf("read auth cache file: %w", err)
	}
	return p, nil
}

func (d *DiskProvider) read(kind Kind, realm string) (svn.Props, error) {
	path, err := d.cachePath(kind, realm)
	if err != nil {
		return nil, err
	}
	p, err := readAuthFile(path)
	if err != nil || p[propRealmString] == nil || string(p[propRealmString]) != realm {
		return nil, unavailable(kind, realm)
	}
	return p, nil
}
