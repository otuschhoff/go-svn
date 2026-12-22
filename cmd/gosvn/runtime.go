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
	"github.com/otuschhoff/go-svn/internal/errctx"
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

// optionParser separates interleaved flags from operands before validating
// the command, so unsupported options are rejected before reading --targets files.
type optionParser struct {
	options                      globalOptions
	flags, operands              []string
	terminated, versionRequested bool
}

func parseOptions(args []string, stdin io.Reader) (globalOptions, []string, error) {
	var p optionParser
	if err := p.scan(args); err != nil {
		return p.options, nil, err
	}
	p.options.verbose = slices.Contains(p.flags, "--verbose")
	if p.versionRequested && (len(p.operands) == 0 || len(p.operands) == 1 && canonicalCommand(p.operands[0]) == "help") {
		p.options.quiet = slices.Contains(p.flags, "--quiet")
		return p.options, []string{"version"}, nil
	}
	if len(p.operands) == 0 {
		return p.options, p.flags, nil
	}
	command := canonicalCommand(p.operands[0])
	if err := p.checkOptions(command); err != nil {
		return p.options, nil, err
	}
	if command == "help" {
		p.operands[0] = "help"
		return p.options, p.operands, nil
	}
	remaining, err := p.commandArgs(command, stdin)
	return p.options, remaining, err
}

func (p *optionParser) scan(args []string) error {
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			p.terminated = true
			p.operands = append(p.operands, args[1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			p.operands = append(p.operands, arg)
			args = args[1:]
			continue
		}
		remaining, err := p.consumeOption(args)
		if err != nil {
			return err
		}
		args = remaining
	}
	return nil
}

func (p *optionParser) consumeOption(args []string) ([]string, error) {
	arg, args := args[0], args[1:]
	name, value, inline, err := p.splitOption(arg[1:])
	if err != nil {
		return nil, err
	}
	switch name {
	case "summarise":
		name = "summarize"
	case "cl":
		name = "changelist"
	}
	if takesValue(name) && !inline {
		if len(args) == 0 {
			return nil, fmt.Errorf("--%s requires a value", name)
		}
		value, args = args[0], args[1:]
	}
	return args, p.addOption(name, value, inline)
}

// splitOption receives the token without its first dash. In a cluster all
// but the last option are switches; a value consumes the rest of the token.
func (p *optionParser) splitOption(token string) (string, string, bool, error) {
	name, value, inline := strings.Cut(token, "=")
	if strings.HasPrefix(name, "-") {
		name = name[1:]
		if len(name) == 1 && shortOptions[name[0]] != "" {
			name = shortOptions[name[0]]
		}
		return name, value, inline, nil
	}
	if knownOption(name) {
		return name, value, inline, nil
	}
	for len(token) > 0 {
		name = shortOptions[token[0]]
		if name == "" {
			return "", "", false, fmt.Errorf("invalid option: -%c", token[0])
		}
		token = token[1:]
		if takesValue(name) {
			value, inline = strings.TrimPrefix(token, "="), token != ""
			break
		}
		if token == "" {
			break
		}
		p.flags = append(p.flags, "--"+name)
	}
	return name, value, inline, nil
}

func (p *optionParser) addOption(name, value string, inline bool) error {
	switch name {
	case "compatible-version":
		if _, err := client.New(nil).WorkingCopyFormat(value); err != nil {
			return errctx.Wrap("check working copy version", err)
		}
		p.flags = append(p.flags, "--compatible-version="+value)
	case "config-dir":
		p.options.configDir = value
	case "config-option":
		p.options.configOptions = append(p.options.configOptions, value)
	case "username":
		p.options.username = value
	case "password-from-stdin":
		p.options.passwordStdin = true
	case "trust-server-cert":
		p.options.trustFailures = strings.TrimPrefix(p.options.trustFailures+",unknown-ca", ",")
	case "password":
		p.options.password = value
		p.options.passwordSet = true
	case "force-interactive":
		p.options.forceInteractive = true
	case "non-interactive":
		p.options.nonInteractive = true
	case "no-auth-cache":
		p.options.noAuthCache = true
	case "trust-server-cert-failures":
		p.options.trustFailures = strings.TrimPrefix(p.options.trustFailures+","+value, ",")
	case "help":
		p.operands = append([]string{"help"}, p.operands...)
	case "version":
		p.versionRequested = true
	default:
		flag := "--" + name
		if takesValue(name) || inline {
			flag += "=" + value
		}
		p.flags = append(p.flags, flag)
	}
	return nil
}

func (p *optionParser) checkOptions(command string) error {
	if p.versionRequested && command != "help" {
		return &optionError{command, "version"}
	}
	allowed, ok := acceptedOptions[command]
	if !ok {
		return nil
	}
	for _, flag := range p.flags {
		name, _, _ := strings.Cut(flag[2:], "=")
		if knownOption(name) && !containsOption(allowed, name) && (command != "import" || name != "parents") {
			return &optionError{command, name}
		}
	}
	return nil
}

func (p *optionParser) applyOption(command, flag string, stdin io.Reader) error {
	name, value, _ := strings.Cut(flag, "=")
	switch name {
	case "--x-viewspec":
		if value != "classic" && value != "svn11" {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("'%s' is not a valid --x-viewspec value", value)}
		}
	case "--editor-cmd":
		p.options.editor = value
	case "--encoding":
		p.options.encoding = value
	case "--force-log":
		p.options.forceLog = true
	case "--message":
		p.options.messageSet = true
		p.options.message = value
	case "--file":
		p.options.messageFile = value
	case "--targets":
		return p.readTargets(stdin, value)
	case "--with-revprop":
		if command == "log" {
			return nil
		}
		if value == "" {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "Revision property pair is empty"}
		}
		if strings.HasPrefix(value, "svn:") {
			return &svn.Error{Code: svn.ErrClientPropertyName, Message: "Standard properties can't be set explicitly as revision properties"}
		}
	}
	return nil
}

func (p *optionParser) readTargets(stdin io.Reader, value string) error {
	data, err := readInput(stdin, value)
	if err != nil {
		return err
	}
	paths := strings.FieldsFunc(string(data), func(r rune) bool { return r == '\r' || r == '\n' })
	if len(paths) == 0 && len(p.operands) == 1 {
		return svn.ErrCLInsufficientArgs
	}
	p.operands = append(p.operands, paths...)
	return nil
}

func normalizeDepth(command string, flags []string) error {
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
				return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "Multiple depth options not allowed"}
			}
			depthSet = true
		}
	}
	return nil
}

func (p *optionParser) commandArgs(command string, stdin io.Reader) ([]string, error) {
	flags := p.flags
	if p.options.passwordStdin && (slices.Contains(flags, "--file=-") || slices.Contains(flags, "--targets=-")) {
		return nil, &svn.Error{Code: svn.ErrCLArgParsingError, Message: "Cannot read both password and file or targets from stdin"}
	}
	for _, flag := range flags {
		if err := p.applyOption(command, flag, stdin); err != nil {
			return nil, err
		}
	}
	flags = slices.DeleteFunc(flags, func(f string) bool { return strings.HasPrefix(f, "--targets=") })
	if err := validateTargets(command, p.operands[1:], flags); err != nil {
		return nil, err
	}
	if p.options.messageSet && p.options.messageFile != "" {
		return nil, &svn.Error{Code: svn.ErrCLArgParsingError, Message: "--message (-m) and --file (-F) are mutually exclusive"}
	}
	flags, err := p.options.commandFlags(command, flags)
	if err != nil {
		return nil, err
	}
	if len(flags) > 0 || p.terminated {
		flags = append(flags, "--")
	}
	return append(append([]string{p.operands[0]}, flags...), p.operands[1:]...), nil
}

// commandFlags removes options already handled globally. Some subcommands
// consume --file or --quiet themselves and need those flags left intact.
func (options *globalOptions) commandFlags(command string, flags []string) ([]string, error) {
	flags = slices.DeleteFunc(flags, func(f string) bool {
		name, _, _ := strings.Cut(f, "=")
		return name == "--encoding" || name == "--editor-cmd" || name == "--force-log" || name == "--message" || name == "--file" && command != "propset"
	})
	if err := normalizeDepth(command, flags); err != nil {
		return nil, err
	}
	if command != "log" && command != "mergeinfo" && command != "status" && command != "proplist" && slices.Contains(flags, "--quiet") {
		options.quiet = true
		flags = slices.DeleteFunc(flags, func(f string) bool { return f == "--quiet" })
	}
	return flags, nil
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
	var rules targetRules
	switch command {
	case "changelist":
		if !slices.Contains(flags, "--remove") && len(targets) > 0 {
			targets = targets[1:]
		}
		fallthrough
	case "add", "commit", "cleanup", "resolve", "resolved", "revert", "status", "update", "upgrade":
		rules.local, rules.noPeg = true, true
	case "delete", "mkdir", "lock", "unlock":
		rules.homogeneous, rules.noPeg = true, true
	case "cat", "blame", "list", "info", "log":
		rules.parsePeg = true
	case "diff":
		rules.homogeneous = len(targets) > 2
	case "copy", "move":
		if len(targets) < 2 {
			return nil
		}
		if mixedTargets(targets[:len(targets)-1]) {
			return &svn.Error{Code: svn.ErrUnsupportedFeature, Message: "Cannot mix repository and working copy sources"}
		}
	case "relocate", "switch", "export":
		start := 1
		if command == "relocate" || slices.Contains(flags, "--relocate") {
			start = 2
		}
		targets = targets[min(start, len(targets)):]
		rules.noPeg = command == "export"
		rules.local = true
	case "import":
		return validateImportTargets(targets)
	default:
		return nil
	}
	return rules.validate(command, targets, flags)
}

type targetRules struct {
	local, homogeneous bool
	noPeg, parsePeg    bool
}

func validateImportTargets(targets []string) error {
	if len(targets) != 2 {
		return nil
	}
	if !isURL(targets[0]) && !isURL(targets[1]) {
		return &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("Invalid URL '%s'", targets[1])}
	}
	return targetRules{local: true}.validate("import", targets[:1], nil)
}

func mixedTargets(targets []string) bool {
	if len(targets) < 2 {
		return false
	}
	remote := isURL(targets[0])
	for _, target := range targets[1:] {
		if isURL(target) != remote {
			return true
		}
	}
	return false
}

func (rules targetRules) validate(command string, targets, flags []string) error {
	if rules.homogeneous && mixedTargets(targets) {
		return &svn.Error{Code: svn.ErrIllegalTarget, Message: "Cannot mix repository and working copy targets"}
	}
	switch command {
	case "delete", "mkdir", "move", "copy":
		if len(targets) > 0 && !isURL(targets[len(targets)-1]) && slices.ContainsFunc(flags, isLogOption) {
			return &svn.Error{Code: svn.ErrCLUnnecessaryLogMessage, Message: "Local, non-commit operations do not take a log message or revision properties"}
		}
	}
	for i, t := range targets {
		if rules.local && isURL(t) {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("'%s' is not a local path", t)}
		}
		if err := checkTargetPath(command, t); err != nil {
			return err
		}
		normalized, err := rules.normalizePeg(t)
		if err != nil {
			return err
		}
		targets[i] = normalized
	}
	return nil
}

func isLogOption(f string) bool {
	return strings.HasPrefix(f, "--message=") || strings.HasPrefix(f, "--with-revprop=") || strings.HasPrefix(f, "--file=")
}

func checkTargetPath(command, path string) error {
	switch command {
	case "add", "mkdir", "copy", "move":
	default:
		return nil
	}
	if isURL(path) {
		if decoded, err := url.PathUnescape(path); err == nil {
			path = decoded
		}
	}
	for _, c := range path {
		if c < 32 || c == 127 {
			return &svn.Error{Code: svn.ErrFSPathSyntax, Message: fmt.Sprintf("Invalid control character '0x%02x' in path '%s'", c, strings.ReplaceAll(path, string(c), fmt.Sprintf("\\%03o", c)))}
		}
	}
	return nil
}

func (rules targetRules) normalizePeg(t string) (string, error) {
	at := strings.LastIndexByte(t, '@')
	if at < 0 || at < strings.LastIndexByte(filepath.ToSlash(t), '/') {
		return t, nil
	}
	if at == 0 {
		return "", &svn.Error{Code: svn.ErrBadFilename, Message: fmt.Sprintf("'%s' is just a peg revision. Maybe try '%s@' instead?", t, t)}
	}
	if rules.noPeg {
		if at != len(t)-1 {
			return "", &svn.Error{Code: svn.ErrIllegalTarget, Message: fmt.Sprintf("'%s': a peg revision is not allowed here", canonicalPegTarget(t, at))}
		}
		return t[:at], nil
	}
	if rules.parsePeg && at != len(t)-1 {
		if _, err := svn.ParseRevision(t[at+1:]); err != nil {
			return "", &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("Syntax error parsing peg revision '%s'", t[at+1:])}
		}
	}
	return t, nil
}

func (options *globalOptions) interactiveMode(stdin io.Reader) (bool, error) {
	if options.forceInteractive && options.nonInteractive {
		return false, &svn.Error{Code: svn.ErrCLArgParsingError, Message: "--non-interactive and --force-interactive are mutually exclusive"}
	}
	input, _ := stdin.(*os.File)
	interactive := !options.nonInteractive && (options.forceInteractive || input != nil && term.IsTerminal(int(input.Fd())))
	if interactive && options.trustFailures != "" {
		return false, &svn.Error{Code: svn.ErrCLArgParsingError, Message: "--trust-server-cert-failures requires --non-interactive"}
	}
	if options.passwordStdin {
		if interactive {
			return false, &svn.Error{Code: svn.ErrCLArgParsingError, Message: "--password-from-stdin requires --non-interactive"}
		}
		password, err := readLine(stdin)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		options.password, options.passwordSet = password, true
	}
	return interactive, nil
}

func (options globalOptions) loadConfig(stderr io.Writer) (*config.Config, error) {
	configuration, err := config.Load(options.configDir)
	if err != nil {
		return nil, errctx.Wrap("load client configuration", err)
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
			return nil, errctx.Wrap("apply configuration override", err)
		}
	}
	return configuration, nil
}

func makeCallbacks(options globalOptions, stdin io.Reader, _, stderr io.Writer) (*ra.Callbacks, error) {
	interactive, err := options.interactiveMode(stdin)
	if err != nil {
		return nil, err
	}
	configuration, err := options.loadConfig(stderr)
	if err != nil {
		return nil, err
	}
	baton := auth.NewCommandLineBaton(configuration, options.noAuthCache)
	baton.ScopedPrompts = true
	baton.DefaultUsername = options.username
	if options.passwordSet || options.password != "" {
		baton.DefaultPassword = &options.password
	}
	if interactive {
		if input, _ := stdin.(*os.File); input == nil || !term.IsTerminal(int(input.Fd())) {
			stdin = bufio.NewReader(stdin)
		}
		baton.Prompt.Simple = simplePrompt(stdin, stderr)
		baton.Prompt.SSHServerTrust = sshServerTrustPrompt(stdin, stderr)
		baton.Prompt.SSLServerTrust = sslServerTrustPrompt(stdin, stderr)
		baton.Prompt.AllowPlaintext = plaintextPrompt(stdin, stderr)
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

func sslServerTrustPrompt(stdin io.Reader, stderr io.Writer) func(context.Context, string, uint32, string, bool) (*auth.Credentials, error) {
	return func(_ context.Context, realm string, failures uint32, certificate string, maySave bool) (*auth.Credentials, error) {
		der, err := base64.StdEncoding.DecodeString(certificate)
		if err != nil {
			return nil, errctx.Wrap("decode certificate for trust prompt", err)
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
}

func plaintextPrompt(stdin io.Reader, stderr io.Writer) func(context.Context, string) (bool, error) {
	answers := map[string]bool{}
	var mu sync.Mutex
	return func(_ context.Context, realm string) (bool, error) {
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
			return nil, errctx.Wrap("check credential prompt context", err)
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
