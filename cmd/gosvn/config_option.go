package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

// libsvn_subr/config_keys.inc, in declaration order for tied scores.
var configKeys = []string{ //nolint:gochecknoglobals // immutable list of known option names
	"http-proxy-host", "http-proxy-port", "http-proxy-username", "http-proxy-password",
	"http-proxy-exceptions", "http-timeout", "http-compression", "neon-debug-mask",
	"http-auth-types", "ssl-authority-files", "ssl-trust-default-ca", "ssl-client-cert-file",
	"ssl-client-cert-password", "ssl-pkcs11-provider", "http-library",
	"store-passwords", "store-plaintext-passwords", "store-auth-creds",
	"store-ssl-client-cert-pp", "store-ssl-client-cert-pp-plaintext", "username",
	"http-bulk-updates", "http-max-connections", "http-chunked-requests",
	"serf-log-components", "serf-log-level", "password-stores", "kwallet-wallet",
	"kwallet-svn-application-name-with-pid", "ssl-client-cert-file-prompt",
	"editor-cmd", "diff-cmd", "diff-extensions", "diff3-cmd", "diff3-has-program-arg",
	"merge-tool-cmd", "global-ignores", "log-encoding", "use-commit-times",
	"template-root", "enable-auto-props", "enable-magic-file", "no-unlock",
	"mime-types-file", "preserved-conflict-file-exts", "interactive-conflicts",
	"memory-cache-size", "diff-ignore-content-type", "exclusive-locking",
	"exclusive-locking-clients", "busy-timeout", "compatible-version",
}

// libsvn_subr/cmdline.c validates each component independently, but still
// applies unrecognized sections and options for forward compatibility.
func checkConfigOption(arg string, stderr io.Writer) (string, error) {
	file, rest, _ := strings.Cut(arg, ":")
	section, assignment, _ := strings.Cut(rest, ":")
	key, _, ok := strings.Cut(assignment, "=")
	if !ok || file == "" || section == "" || key == "" || strings.Contains(key, ":") {
		return "", svn.NewError(svn.ErrCLArgParsingError, "Invalid syntax of argument of --config-option")
	}
	check := func(value string, choices []string) bool {
		if slices.Contains(choices, value) {
			return true
		}
		fmt.Fprintf(stderr, "%s: warning: W205000: Ignoring unknown value '%s'", diagnosticName(), value)
		if match := mostSimilar(value, choices); match != "" {
			fmt.Fprintf(stderr, "; did you mean '%s'?", match)
		}
		fmt.Fprintln(stderr)
		return false
	}
	if check(file, []string{"servers", "config"}) && check(section, []string{"groups", "global", "auth", "helpers", "miscellany", "tunnels", "auto-props", "working-copy"}) {
		switch section {
		case "groups", "tunnels", "auto-props":
		default:
			check(key, configKeys)
		}
	}
	return file, nil
}

// svn_string__similarity: twice the byte LCS length divided by total length,
// rounded to millionths. Only suggest matches scoring at least two thirds.
func mostSimilar(value string, choices []string) string {
	best, score := "", 0
	for _, choice := range choices {
		if len(value) > 2*len(choice) {
			continue
		}
		total := len(value) + len(choice)
		s := (2_000_000*commonBytes(value, choice) + total/2) / total
		if s >= 666667 && s > score {
			best, score = choice, s
		}
	}
	return best
}

// commonBytes returns the length of the longest common subsequence.
func commonBytes(value, choice string) int {
	row := make([]int, len(choice)+1)
	for i := 0; i < len(value); i++ {
		prev := 0
		for j := 0; j < len(choice); j++ {
			above := row[j+1]
			if value[i] == choice[j] {
				row[j+1] = prev + 1
			} else {
				row[j+1] = max(above, row[j])
			}
			prev = above
		}
	}
	return row[len(choice)]
}
