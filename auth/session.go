package auth

import (
	"context"
	"errors"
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
			return b, err
		}
		server, err := config.ParseBool(cfg.ServerOption(host, opt, ""), true)
		if err != nil {
			return b, err
		}
		if !enabled || !server {
			if opt == "store-passwords" {
				b.StorePasswords = false
			} else {
				b.NoAuthCache = true
			}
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
		return b, err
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
	if yes {
		return PlaintextAlways, nil
	}
	return PlaintextNever, err
}

// Username-only records supply a prompt default, never an empty password.
func (b *Baton) defaults(d *DiskProvider, kind Kind, realm, name string) (*Credentials, string) {
	var p svn.Props
	if d != nil {
		p, _ = d.read(kind, realm)
	}
	cached := string(p["username"])
	supplied := name != ""
	if !supplied {
		name = cached
	}
	if name == "" && kind == Simple {
		name = b.serverUsername
	}
	if name == "" && (kind == Username || b.DefaultPassword != nil) && (kind != Username || b.Prompt.Username == nil) {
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
	have := name == cached && string(p["passtype"]) == "simple" && p["password"] != nil
	if b.DefaultPassword != nil {
		c.Password = *b.DefaultPassword
		c.MaySave = name != cached || have && c.Password != string(p["password"])
	} else if have {
		c.Password = string(p["password"])
	} else {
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
	for _, kind := range []Kind{Simple, Username, SSLServerTrust, SSLClientCert, SSLClientCertPassword} {
		dir := filepath.Join(d.Directory, string(kind))
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !entry.Type().IsRegular() || len(entry.Name()) != 32 {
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
	}
	return nil
}

func readAuthFile(path string) (svn.Props, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return hashfile.Read(f)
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
