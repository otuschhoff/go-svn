package main

import (
	"context"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/internal/apr"
	"github.com/otuschhoff/go-svn/svn"
)

func matchesCredential(kind auth.Kind, realm string, p svn.Props, cert *x509.Certificate, pattern string) bool {
	pattern = "*" + pattern + "*"
	if apr.Match(pattern, string(kind)) || apr.Match(pattern, realm) {
		return true
	}
	for key, value := range p {
		switch key {
		case "password", "passphrase":
			continue
		case "ascii_cert":
			if cert != nil && matchesCertificate(cert, pattern) {
				return true
			}
		default:
			if apr.Match(pattern, string(value)) {
				return true
			}
		}
	}
	return false
}

func matchesCertificate(cert *x509.Certificate, pattern string) bool {
	if apr.Match(pattern, cert.Subject.String()) || apr.Match(pattern, cert.Issuer.String()) {
		return true
	}
	folded := strings.ToLower(pattern)
	if apr.Match(folded, fmt.Sprintf("%x", sha1.Sum(cert.Raw))) {
		return true
	}
	return slices.ContainsFunc(cert.DNSNames, func(host string) bool {
		return apr.Match(folded, strings.ToLower(host))
	})
}

func (cmd *command) listAuth(ctx context.Context, args []string) error {
	flags := newFlagSet("auth", cmd.stderr)
	remove := flags.Bool("remove", false, "delete matches")
	show := flags.Bool("show-passwords", false, "display secrets")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse auth flags: %w", err)
	}
	patterns := flags.Args()
	if *remove && len(patterns) == 0 {
		return svn.ErrCLInsufficientArgs
	}
	dir := cmd.client.Callbacks.Config.Directory()
	disk := auth.NewDiskProvider(filepath.Join(dir, "auth"))
	count := 0
	err := disk.Walk(ctx, func(kind auth.Kind, realm string, p svn.Props) error {
		var cert *x509.Certificate
		if raw := p["ascii_cert"]; raw != nil {
			der, _ := base64.StdEncoding.DecodeString(string(raw))
			cert, _ = x509.ParseCertificate(der)
		}
		for _, pattern := range patterns {
			if !matchesCredential(kind, realm, p, cert, pattern) {
				return nil
			}
		}
		count++
		if *remove {
			return disk.Clear(kind, realm)
		}
		return cmd.printCredential(kind, realm, p, cert, *show)
	})
	if err != nil {
		return err
	}
	return cmd.printAuthSummary(dir, count, len(patterns) > 0, *remove)
}

func (cmd *command) printCredential(kind auth.Kind, realm string, p svn.Props, cert *x509.Certificate, show bool) error {
	fmt.Fprintln(cmd.stdout, strings.Repeat("-", 72))
	fmt.Fprintf(cmd.stdout, "Credential kind: %s\nAuthentication realm: %s\n", kind, realm)
	for _, key := range slices.Sorted(maps.Keys(p)) {
		value := string(p[key])
		label := key
		switch key {
		case "svn:realmstring":
			continue
		case "password", "passphrase":
			label = strings.ToUpper(key[:1]) + key[1:]
			if !show {
				value = "[not shown]"
			}
		case "passtype":
			label = "Password cache"
		case "username":
			label = "Username"
		case "public_key":
			label = "Public key"
		case "failures":
			if err := cmd.printTrustFailures(value); err != nil {
				return err
			}
			continue
		case "ascii_cert":
			cmd.printCertificate(cert)
			continue
		}
		fmt.Fprintf(cmd.stdout, "%s: %s\n", label, value)
	}
	fmt.Fprintln(cmd.stdout)
	return nil
}

func (cmd *command) printTrustFailures(value string) error {
	bits, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return fmt.Errorf("parse certificate failures: %w", err)
	}
	if bits&uint64(auth.SSLTrustNotYetValid|auth.SSLTrustExpired|auth.SSLTrustCNMismatch|auth.SSLTrustUnknownCA|auth.SSLTrustOther) == 0 {
		return nil
	}
	fmt.Fprintln(cmd.stdout, "Automatic certificate validity check failed because:")
	for _, failure := range []struct {
		bit     uint64
		message string
	}{
		{uint64(auth.SSLTrustNotYetValid), "The certificate is not yet valid."},
		{uint64(auth.SSLTrustExpired), "The certificate has expired."},
		{uint64(auth.SSLTrustCNMismatch), "The certificate's Common Name (hostname) does not match the remote hostname."},
		{uint64(auth.SSLTrustUnknownCA), "The certificate issuer is unknown."},
		{uint64(auth.SSLTrustOther), "Unknown verification failure."},
	} {
		if bits&failure.bit != 0 {
			fmt.Fprintln(cmd.stdout, "  "+failure.message)
		}
	}
	return nil
}

func (cmd *command) printCertificate(cert *x509.Certificate) {
	if cert == nil {
		return
	}
	const layout = "2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)"
	fmt.Fprintf(cmd.stdout, "Subject: %s\nValid from: %s\nValid until: %s\nIssuer: %s\nFingerprint: %x\n", cert.Subject, cert.NotBefore.Local().Format(layout), cert.NotAfter.Local().Format(layout), cert.Issuer, sha1.Sum(cert.Raw))
	if len(cert.DNSNames) > 0 {
		fmt.Fprintln(cmd.stdout, "Hostnames:", strings.Join(cert.DNSNames, ", "))
	}
}

func (cmd *command) printAuthSummary(dir string, count int, filtered, removed bool) error {
	matching, plural := "", "s"
	if filtered {
		if count == 0 {
			return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("Credentials cache in '%s' contains no matching credentials", dir))
		}
		matching = "matching "
	}
	if count == 0 {
		fmt.Fprintf(cmd.stdout, "Credentials cache in '%s' is empty\n", dir)
		return nil
	}
	if count == 1 {
		plural = ""
	}
	if removed {
		fmt.Fprintf(cmd.stdout, "Deleted %d matching credential%s from '%s'\n", count, plural, dir)
		return nil
	}
	fmt.Fprintf(cmd.stdout, "Credentials cache in '%s' contains %d %scredential%s\n", dir, count, matching, plural)
	return nil
}
