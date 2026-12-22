package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/term"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

type globalOptions struct {
	quiet            bool
	verbose          bool
	messageSet       bool
	message          string
	messageFile      string
	encoding         string
	forceLog         bool
	passwordStdin    bool
	configDir        string
	configOptions    []string
	username         string
	password         string
	passwordSet      bool
	nonInteractive   bool
	forceInteractive bool
	editor           string
	noAuthCache      bool
	trustFailures    string
}

func parseGlobalOptions(args []string) (globalOptions, []string, error) {
	return parseOptions(args, os.Stdin)
}

func parseOptions(args []string, stdin io.Reader) (globalOptions, []string, error) {
	var options globalOptions
	var flags, operands []string
	var terminated, versionRequested bool
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			terminated = true
			operands = append(operands, args...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			operands = append(operands, arg)
			continue
		}
		name, value, inline := strings.Cut(strings.TrimPrefix(arg, "-"), "=")
		if strings.HasPrefix(name, "-") {
			name = name[1:]
			if len(name) == 1 && shortOptions[name[0]] != "" {
				name = shortOptions[name[0]]
			}
		} else if !knownOption(name) {
			// A short option taking a value consumes the rest of the cluster.
			cluster := arg[1:]
			for len(cluster) > 0 {
				name = shortOptions[cluster[0]]
				if name == "" {
					return options, nil, fmt.Errorf("invalid option: -%c", cluster[0])
				}
				cluster = cluster[1:]
				if takesValue(name) {
					value, inline = strings.TrimPrefix(cluster, "="), cluster != ""
					break
				}
				if cluster == "" {
					break
				}
				flags = append(flags, "--"+name)
			}
		}
		if name == "summarise" {
			name = "summarize"
		}
		if name == "cl" {
			name = "changelist"
		}
		if takesValue(name) && !inline {
			if len(args) == 0 {
				return options, nil, fmt.Errorf("--%s requires a value", name)
			}
			value, args = args[0], args[1:]
		}
		switch name {
		case "compatible-version":
			if _, err := client.New(nil).WorkingCopyFormat(value); err != nil {
				return options, nil, err
			}
			flags = append(flags, "--compatible-version="+value)
		case "config-dir":
			options.configDir = value
		case "config-option":
			options.configOptions = append(options.configOptions, value)
		case "username":
			options.username = value
		case "password-from-stdin":
			options.passwordStdin = true
		case "trust-server-cert":
			options.trustFailures = strings.TrimPrefix(options.trustFailures+",unknown-ca", ",")
		case "password":
			options.password = value
			options.passwordSet = true
		case "force-interactive":
			options.forceInteractive = true
		case "non-interactive":
			options.nonInteractive = true
		case "no-auth-cache":
			options.noAuthCache = true
		case "trust-server-cert-failures":
			options.trustFailures = strings.TrimPrefix(options.trustFailures+","+value, ",")
		case "help":
			operands = append([]string{"help"}, operands...)
		case "version":
			versionRequested = true
		default:
			flag := "--" + name
			if takesValue(name) || inline {
				flag += "=" + value
			}
			flags = append(flags, flag)
		}
	}
	options.verbose = slices.Contains(flags, "--verbose")
	if versionRequested && (len(operands) == 0 || len(operands) == 1 && canonicalCommand(operands[0]) == "help") {
		options.quiet = slices.Contains(flags, "--quiet")
		return options, []string{"version"}, nil
	}
	if len(operands) == 0 {
		return options, flags, nil
	}
	command := canonicalCommand(operands[0])
	if versionRequested && command != "help" {
		return options, nil, &optionError{command, "version"}
	}
	if allowed, ok := acceptedOptions[command]; ok {
		for _, flag := range flags {
			name, _, _ := strings.Cut(flag[2:], "=")
			if knownOption(name) && !containsOption(allowed, name) && (command != "import" || name != "parents") {
				return options, nil, &optionError{command, name}
			}
		}
	}
	if command == "help" {
		operands[0] = "help"
		return options, operands, nil
	}
	if options.passwordStdin && (slices.Contains(flags, "--file=-") || slices.Contains(flags, "--targets=-")) {
		return options, nil, svn.NewError(svn.ErrCLArgParsingError, "Cannot read both password and file or targets from stdin")
	}
	for _, f := range flags {
		name, value, _ := strings.Cut(f, "=")
		switch name {
		case "--x-viewspec":
			if value != "classic" && value != "svn11" {
				return options, nil, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' is not a valid --x-viewspec value", value))
			}
		case "--editor-cmd":
			options.editor = value
		case "--encoding":
			options.encoding = value
		case "--force-log":
			options.forceLog = true
		case "--message":
			options.messageSet = true
			options.message = value
		case "--file":
			options.messageFile = value
		case "--targets":
			data, err := readInput(stdin, value)
			if err != nil {
				return options, nil, err
			}
			paths := strings.FieldsFunc(string(data), func(r rune) bool { return r == '\r' || r == '\n' })
			if len(paths) == 0 && len(operands) == 1 {
				return options, nil, svn.ErrCLInsufficientArgs
			}
			operands = append(operands, paths...)
		case "--with-revprop":
			if command != "log" {
				prop, _, _ := strings.Cut(value, "=")
				if value == "" {
					return options, nil, svn.NewError(svn.ErrCLArgParsingError, "Revision property pair is empty")
				}
				if strings.HasPrefix(prop, "svn:") {
					return options, nil, svn.NewError(svn.ErrClientPropertyName, "Standard properties can't be set explicitly as revision properties")
				}
			}
		}
	}
	flags = slices.DeleteFunc(flags, func(f string) bool { return strings.HasPrefix(f, "--targets=") })
	if err := validateTargets(command, operands[1:], flags); err != nil {
		return options, nil, err
	}
	if options.messageSet && options.messageFile != "" {
		return options, nil, svn.NewError(svn.ErrCLArgParsingError, "--message (-m) and --file (-F) are mutually exclusive")
	}
	flags = slices.DeleteFunc(flags, func(f string) bool {
		name, _, _ := strings.Cut(f, "=")
		return name == "--encoding" || name == "--editor-cmd" || name == "--force-log" || name == "--message" || name == "--file" && command != "propset"
	})
	depthSet := false
	for i, f := range flags {
		switch f {
		case "--recursive":
			flags[i] = "--depth=infinity"
		case "--non-recursive":
			depth := "files"
			switch command {
			case "status":
				depth = "immediates"
			case "add", "commit", "revert":
				depth = "empty"
			}
			flags[i] = "--depth=" + depth
		}
		if strings.HasPrefix(flags[i], "--depth=") {
			if depthSet {
				return options, nil, svn.NewError(svn.ErrCLArgParsingError, "Multiple depth options not allowed")
			}
			depthSet = true
		}
	}
	if command != "log" && command != "mergeinfo" && command != "status" && command != "proplist" && slices.Contains(flags, "--quiet") {
		options.quiet = true
		flags = slices.DeleteFunc(flags, func(f string) bool { return f == "--quiet" })
	}
	if len(flags) > 0 || terminated {
		flags = append(flags, "--")
	}
	return options, append(append([]string{operands[0]}, flags...), operands[1:]...), nil
}

// cmdline.c canonicalizes the path before reattaching its peg.
func canonicalPegTarget(t string, at int) string {
	if isURL(t) {
		return t
	}
	p := filepath.Clean(t[:at])
	if p == "." {
		p = ""
	}
	return p + t[at:]
}

// Normalize all operands before acting on the first one (svn/util.c).
func validateTargets(command string, targets, flags []string) error {
	local, homogeneous, noPeg, parsePeg := false, false, false, false
	switch command {
	case "changelist":
		if !slices.Contains(flags, "--remove") && len(targets) > 0 {
			targets = targets[1:]
		}
		fallthrough
	case "add", "commit", "cleanup", "resolve", "resolved", "revert", "status", "update", "upgrade":
		local, noPeg = true, true
	case "delete", "mkdir", "lock", "unlock":
		homogeneous, noPeg = true, true
	case "cat", "blame", "list", "info", "log":
		parsePeg = true
	case "diff":
		homogeneous = len(targets) > 2
	case "copy", "move":
		if len(targets) < 2 {
			return nil
		}
		for _, src := range targets[:len(targets)-1] {
			if isURL(src) != isURL(targets[0]) {
				return svn.NewError(svn.ErrUnsupportedFeature, "Cannot mix repository and working copy sources")
			}
		}
	case "relocate", "switch", "export":
		start := 1
		if command == "relocate" || slices.Contains(flags, "--relocate") {
			start = 2
		}
		targets = targets[min(start, len(targets)):]
		noPeg = command == "export"
		local = true
	case "import":
		if len(targets) != 2 {
			return nil
		}
		if !isURL(targets[0]) && !isURL(targets[1]) {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid URL '%s'", targets[1]))
		}
		local = true
		targets = targets[:1]
	default:
		return nil
	}
	if homogeneous && len(targets) > 0 {
		for _, t := range targets[1:] {
			if isURL(t) != isURL(targets[0]) {
				return svn.NewError(svn.ErrIllegalTarget, "Cannot mix repository and working copy targets")
			}
		}
	}
	if len(targets) > 0 && (command == "delete" || command == "mkdir" || command == "move" || command == "copy") && !isURL(targets[len(targets)-1]) {
		for _, f := range flags {
			if strings.HasPrefix(f, "--message=") || strings.HasPrefix(f, "--with-revprop=") || strings.HasPrefix(f, "--file=") {
				return svn.NewError(svn.ErrCLUnnecessaryLogMessage, "Local, non-commit operations do not take a log message or revision properties")
			}
		}
	}
	for i, t := range targets {
		if local && isURL(t) {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' is not a local path", t))
		}

		if command == "add" || command == "mkdir" || command == "copy" || command == "move" {
			path := t
			if isURL(t) {
				if decoded, err := url.PathUnescape(t); err == nil {
					path = decoded
				}
			}
			for _, c := range path {
				if c < 32 || c == 127 {
					return svn.NewError(svn.ErrFSPathSyntax, fmt.Sprintf("Invalid control character '0x%02x' in path '%s'", c, strings.ReplaceAll(path, string(c), fmt.Sprintf("\\%03o", c))))
				}
			}
		}
		at := strings.LastIndexByte(t, '@')
		if at < 0 || at < strings.LastIndexByte(filepath.ToSlash(t), '/') {
			continue
		}
		if at == 0 {
			return svn.NewError(svn.ErrBadFilename, fmt.Sprintf("'%s' is just a peg revision. Maybe try '%s@' instead?", t, t))
		}
		if !noPeg {
			if parsePeg && at != len(t)-1 {
				if _, err := svn.ParseRevision(t[at+1:]); err != nil {
					return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Syntax error parsing peg revision '%s'", t[at+1:]))
				}
			}
			continue
		}
		if at != len(t)-1 {
			return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s': a peg revision is not allowed here", canonicalPegTarget(t, at)))
		}
		targets[i] = t[:at]
	}
	return nil
}

func makeCallbacks(options globalOptions, stdin io.Reader, stdout, stderr io.Writer) (*ra.Callbacks, error) {
	if options.forceInteractive && options.nonInteractive {
		return nil, svn.NewError(svn.ErrCLArgParsingError, "--non-interactive and --force-interactive are mutually exclusive")
	}
	input, _ := stdin.(*os.File)
	interactive := !options.nonInteractive && (options.forceInteractive || input != nil && term.IsTerminal(int(input.Fd())))
	if interactive && options.trustFailures != "" {
		return nil, svn.NewError(svn.ErrCLArgParsingError, "--trust-server-cert-failures requires --non-interactive")
	}
	if options.passwordStdin {
		if interactive {
			return nil, svn.NewError(svn.ErrCLArgParsingError, "--password-from-stdin requires --non-interactive")
		}
		password, err := readLine(stdin)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		options.password, options.passwordSet = password, true
	}
	configuration, err := config.Load(options.configDir)
	if err != nil {
		return nil, err
	}
	for _, override := range options.configOptions {
		file, err := checkConfigOption(override, stderr)
		if err != nil {
			return nil, err
		}
		if file != "servers" && file != "config" {
			fmt.Fprintf(stderr, "%s: warning: W205000: Unrecognized file in argument of --config-option\n", diagnosticName())
			continue
		}
		if err := configuration.ApplyOverride(override); err != nil {
			return nil, err
		}
	}
	baton := auth.NewCommandLineBaton(configuration, options.noAuthCache)
	baton.ScopedPrompts = true
	baton.DefaultUsername = options.username
	if options.passwordSet || options.password != "" {
		baton.DefaultPassword = &options.password
	}
	if interactive {
		if input == nil || !term.IsTerminal(int(input.Fd())) {
			stdin = bufio.NewReader(stdin)
		}
		baton.Prompt.Simple = simplePrompt(stdin, stderr)
		baton.Prompt.SSHServerTrust = sshServerTrustPrompt(stdin, stderr)
		baton.Prompt.SSLServerTrust = func(_ context.Context, realm string, failures uint32, certificate string, maySave bool) (*auth.Credentials, error) {
			der, err := base64.StdEncoding.DecodeString(certificate)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(stderr, "Error validating server certificate for '%s' (failures: %#x).\nSHA-256: %X\n", realm, failures, sha256.Sum256(der))
			prompt := "(R)eject or accept (t)emporarily? "
			if maySave {
				prompt = "(R)eject, accept (t)emporarily or accept (p)ermanently? "
			}
			answer, err := readPromptLine(stdin, stderr, prompt)
			if err != nil {
				return nil, err
			}
			permanent := maySave && strings.EqualFold(answer, "p")
			if !permanent && !strings.EqualFold(answer, "t") {
				return nil, svn.ErrAuthnCredsUnavailable
			}
			return &auth.Credentials{Failures: failures, MaySave: permanent}, nil
		}
		answers := map[string]bool{}
		var mu sync.Mutex
		baton.Prompt.AllowPlaintext = func(_ context.Context, realm string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			if answer, ok := answers[realm]; ok {
				return answer, nil
			}
			fmt.Fprintf(stderr, "Authentication realm: %s\n", realm)
			for {
				value, err := readPromptLine(stdin, stderr, "Store password unencrypted (yes/no)? ")
				if err != nil {
					return false, err
				}
				switch strings.ToLower(value) {
				case "yes", "y":
					answers[realm] = true
					return true, nil
				case "no", "n":
					answers[realm] = false
					return false, nil
				}
			}
		}
	}
	if options.trustFailures != "" {
		acceptedFailures, err := parseTrustFailures(options.trustFailures)
		if err != nil {
			return nil, err
		}
		baton.Prompt.SSLServerTrust = func(_ context.Context, _ string, failures uint32, _ string, _ bool) (*auth.Credentials, error) {
			if failures&^acceptedFailures != 0 {
				return nil, fmt.Errorf("%w: server certificate has unaccepted failures", svn.ErrAuthnCredsUnavailable)
			}
			return &auth.Credentials{Failures: failures}, nil
		}
	}
	return &ra.Callbacks{Auth: baton, Config: configuration}, nil
}

func parseTrustFailures(value string) (uint32, error) {
	known := map[string]uint32{
		"not-yet-valid": auth.SSLTrustNotYetValid,
		"expired":       auth.SSLTrustExpired,
		"cn-mismatch":   auth.SSLTrustCNMismatch,
		"unknown-ca":    auth.SSLTrustUnknownCA,
		"other":         auth.SSLTrustOther,
	}
	var failures uint32
	for _, name := range strings.Split(value, ",") {
		name = strings.TrimSpace(name)
		failure, ok := known[name]
		if !ok {
			return 0, fmt.Errorf("invalid certificate failure %q", name)
		}
		failures |= failure
	}
	return failures, nil
}

func sshServerTrustPrompt(stdin io.Reader, stderr io.Writer) func(context.Context, string, string, string, string, bool) (*auth.Credentials, error) {
	return func(ctx context.Context, realm, keyType, fingerprint, publicKey string, maySave bool) (*auth.Credentials, error) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ssh trust prompt canceled: %w", err)
		}
		fmt.Fprintf(stderr, "The authenticity of host '%s' can't be established.\n%s key fingerprint is %s.\n", realm, keyType, fingerprint)
		prompt := "(R)eject or accept (t)emporarily? "
		if maySave {
			prompt = "(R)eject, accept (t)emporarily or accept (p)ermanently? "
		}
		answer, err := readPromptLine(stdin, stderr, prompt)
		if err != nil {
			return nil, fmt.Errorf("read ssh trust prompt: %w", err)
		}
		permanent := maySave && strings.EqualFold(answer, "p")
		if !permanent && !strings.EqualFold(answer, "t") {
			return nil, svn.ErrAuthnCredsUnavailable
		}
		return &auth.Credentials{Kind: auth.SSHServerTrust, Realm: realm, Certificate: publicKey, MaySave: permanent}, nil
	}
}

func simplePrompt(stdin io.Reader, stderr io.Writer) func(context.Context, string, string, bool) (*auth.Credentials, error) {
	return func(ctx context.Context, realm, username string, maySave bool) (*auth.Credentials, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if username == "" {
			value, err := readPromptLine(stdin, stderr, "Username: ")
			if err != nil {
				return nil, err
			}
			username = value
		}
		fmt.Fprintf(stderr, "Authentication realm: %s\nPassword for '%s': ", realm, username)
		password, err := readPassword(stdin)
		fmt.Fprintln(stderr)
		if err != nil {
			return nil, err
		}
		return &auth.Credentials{Username: username, Password: password, MaySave: maySave}, nil
	}
}

func readPromptLine(input io.Reader, output io.Writer, prompt string) (string, error) {
	fmt.Fprint(output, prompt)
	line, err := readLine(input)
	return strings.TrimSpace(line), err
}

func readPassword(input io.Reader) (string, error) {
	if file, ok := input.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		value, err := term.ReadPassword(int(file.Fd()))
		return string(value), err
	}
	return readLine(input)
}

func readLine(input io.Reader) (string, error) {
	reader, ok := input.(*bufio.Reader)
	if !ok {
		reader = bufio.NewReader(input)
	}
	line, err := reader.ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}
