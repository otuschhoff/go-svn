package auth

import (
	"cmp"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// NewCommandLineBaton opts into the auth cache of a config.Load directory.
// NoAuthCache disables writes, not reads. Set Prompt for interactive use;
// ra.Open applies the config's per-server storage policy via ForSession.
func NewCommandLineBaton(cfg *config.Config, noAuthCache bool) Baton {
	b := Baton{NoAuthCache: noAuthCache, StorePasswords: true, StorePlaintext: PlaintextAsk}
	if cfg != nil && cfg.Directory() != "" {
		b.Providers = []Provider{NewDiskProvider(filepath.Join(cfg.Directory(), "auth"))}
	}
	return b
}

// ForSession applies libsvn_subr/auth.c's per-server policy to a copy.
func (b Baton) ForSession(cfg *config.Config, host string) (Baton, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	for _, opt := range []string{"store-passwords", "store-auth-creds"} {
		enabled, err := cfg.GetBool("auth", opt, true)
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
		if opt == "store-passwords" {
			b.StorePasswords = false
		} else {
			b.NoAuthCache = true
		}
	}
	b.serverUsername = cfg.ServerOption(host, "username", "")
	var err error
	b.StorePlaintext, err = plaintextPolicy(cfg.ServerOption(host, "store-plaintext-passwords", ""), b.StorePlaintext)
	if err != nil {
		return b, err
	}
	enabled, err := config.ParseBool(cfg.ServerOption(host, "store-ssl-client-cert-pp", ""), true)
	if err != nil {
		return b, fmt.Errorf("server option store-ssl-client-cert-pp: %w", err)
	}
	b.passphrasePolicy = PlaintextNever
	if enabled {
		b.passphrasePolicy, err = plaintextPolicy(cfg.ServerOption(host, "store-ssl-client-cert-pp-plaintext", ""), PlaintextAsk)
	}
	return b, err
}

func plaintextPolicy(value string, fallback PlaintextPolicy) (PlaintextPolicy, error) {
	switch strings.ToLower(value) {
	case "":
		return fallback, nil
	case "ask":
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
	cached := string(p["username"])
	supplied := name != ""
	name = cmp.Or(name, cached)
	if kind == Simple {
		name = cmp.Or(name, b.serverUsername)
	}
	useCurrent := kind == Username && b.Prompt.Username == nil ||
		kind == Simple && b.DefaultPassword != nil
	if name == "" && useCurrent {
		if current, err := user.Current(); err == nil {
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
	hasCachedPassword := name == cached && string(p["passtype"]) == "simple" && p["password"] != nil
	switch {
	case b.DefaultPassword != nil:
		c.Password = *b.DefaultPassword
		c.MaySave = name != cached || hasCachedPassword && c.Password != string(p["password"])
	case hasCachedPassword:
		c.Password = string(p["password"])
	default:
		return nil, name
	}
	return c, name
}

// Accepted is called only after successful authentication. Cache I/O is
// best-effort, as in the Subversion file providers.
func (b *Baton) Accepted(ctx context.Context, c *Credentials) {
	if c != nil && c.MaySave {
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
		result = append(result, CacheEntry{Kind: kind, Realm: realm, Username: string(p["username"]), PasswordType: string(p["passtype"]), HasPassword: p["password"] != nil})
		return nil
	})
	return result, err
}

// Walk visits validated disk records. Values may include plaintext secrets.
func (d *DiskProvider) Walk(ctx context.Context, visit func(Kind, string, svn.Props) error) error {
	for _, kind := range []Kind{Simple, Username, SSLServerTrust, SSHServerTrust, SSLClientCert, SSLClientCertPassword} {
		if err := d.walkKind(ctx, kind, visit); err != nil {
			return err
		}
	}
	return nil
}

const authCacheKeyHexLen = md5.Size * 2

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
		realm := string(p["svn:realmstring"])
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
	p, err := hashfile.Read(f)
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
	if err != nil || p["svn:realmstring"] == nil || string(p["svn:realmstring"]) != realm {
		return nil, unavailable(kind, realm)
	}
	return p, nil
}
