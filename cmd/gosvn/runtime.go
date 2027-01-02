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
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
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

// optionParser separates the global options, command flags and operands of a command line.
type optionParser struct {
	options         globalOptions
	flags, operands []string
	terminated      bool // by "--"
	version         bool
}

func parseOptions(args []string, stdin io.Reader) (globalOptions, []string, error) {
	p := &optionParser{}
	if err := p.scan(args); err != nil {
		return p.options, nil, err
	}
	p.options.verbose = slices.Contains(p.flags, "--verbose")
	if p.version && (len(p.operands) == 0 || len(p.operands) == 1 && canonicalCommand(p.operands[0]) == "help") {
		p.options.quiet = slices.Contains(p.flags, "--quiet")
		return p.options, []string{"version"}, nil
	}
	if len(p.operands) == 0 {
		return p.options, p.flags, nil
	}
	command := canonicalCommand(p.operands[0])
	if p.version && command != "help" {
		return p.options, nil, &optionError{command, "version"}
	}
	if err := checkAcceptedOptions(command, p.flags); err != nil {
		return p.options, nil, err
	}
	if command == "help" {
		p.operands[0] = "help"
		return p.options, p.operands, nil
	}
	if err := p.finish(command, stdin); err != nil {
		return p.options, nil, err
	}
	return p.options, append(append([]string{p.operands[0]}, p.flags...), p.operands[1:]...), nil
}

func (p *optionParser) scan(args []string) error {
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch {
		case arg == "--":
			p.terminated = true
			p.operands = append(p.operands, args...)
			return nil
		case arg == "-" || !strings.HasPrefix(arg, "-"):
			p.operands = append(p.operands, arg)
			continue
		}
		name, value, inline, err := p.split(arg)
		if err != nil {
			return err
		}
		if takesValue(name) && !inline {
			if len(args) == 0 {
				if !strings.HasPrefix(arg, "--") {
					arg = arg[len(arg)-1:]
				}
				return syntaxError(diagnosticName() + ": missing argument: " + arg)
			}
			value, args = args[0], args[1:]
		}
		if err = p.set(name, value, inline); err != nil {
			return err
		}
	}
	return nil
}

// split returns the long name of an option, and its value if the argument contains one.
func (p *optionParser) split(arg string) (string, string, bool, error) {
	name, value, inline := strings.Cut(strings.TrimPrefix(arg, "-"), "=")
	if long, ok := strings.CutPrefix(name, "-"); ok {
		name = long
		if len(name) == 1 && shortOptions[name[0]] != "" {
			name = shortOptions[name[0]]
		}
	} else if !knownOption(name) {
		var err error
		name, value, inline, err = p.splitCluster(arg[1:])
		if err != nil {
			return "", "", false, err
		}
	}
	switch name {
	case "summarise":
		name = "summarize"
	case "cl":
		name = "changelist"
	}
	return name, value, inline, nil
}

// splitCluster handles all but the last option of a nonempty cluster of short options.
func (p *optionParser) splitCluster(cluster string) (string, string, bool, error) {
	for {
		name := shortOptions[cluster[0]]
		if name == "" {
			return "", "", false, syntaxError(diagnosticName() + ": invalid option character: " + cluster[:1])
		}
		cluster = cluster[1:]
		if takesValue(name) {
			// A short option taking a value consumes the rest of the cluster.
			return name, strings.TrimPrefix(cluster, "="), cluster != "", nil
		}
		if cluster == "" {
			return name, "", false, nil
		}
		p.flags = append(p.flags, "--"+name)
	}
}

func (p *optionParser) set(name, value string, inline bool) error {
	options := &p.options
	switch name {
	case "compatible-version":
		if _, err := client.New(nil).WorkingCopyFormat(value); err != nil {
			return err
		}
		p.flags = append(p.flags, "--compatible-version="+value)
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
		p.operands = append([]string{"help"}, p.operands...)
	case "version":
		p.version = true
	default:
		if !knownOption(name) {
			return syntaxError(diagnosticName() + ": invalid option: --" + name)
		}
		if inline && !takesValue(name) {
			return syntaxError(diagnosticName() + ": erroneous argument: --" + name + "=" + value)
		}
		flag := "--" + name
		if takesValue(name) {
			flag += "=" + value
		}
		p.flags = append(p.flags, flag)
	}
	return nil
}

func checkAcceptedOptions(command string, flags []string) error {
	allowed, ok := acceptedOptions[command]
	if !ok {
		return nil
	}
	for _, flag := range flags {
		name, _, _ := strings.Cut(flag[2:], "=")
		if knownOption(name) && !containsOption(allowed, name) && (command != "import" || name != "parents") {
			return &optionError{command, name}
		}
	}
	return nil
}

// finish moves the options that every command shares out of the flags and checks the operands.
func (p *optionParser) finish(command string, stdin io.Reader) error {
	if p.options.passwordStdin && (slices.Contains(p.flags, "--file=-") || slices.Contains(p.flags, "--targets=-")) {
		return svn.NewError(svn.ErrCLArgParsingError, "Cannot read both password and file or targets from stdin")
	}
	if err := p.applyFlags(command, stdin); err != nil {
		return err
	}
	if err := checkExclusive(command, p.flags); err != nil {
		return err
	}
	p.flags = slices.DeleteFunc(p.flags, func(f string) bool { return strings.HasPrefix(f, "--targets=") })
	if err := validateTargets(command, p.operands[1:], p.flags); err != nil {
		return helpHint(command, err)
	}
	if p.options.messageSet && p.options.messageFile != "" {
		return svn.NewError(svn.ErrCLArgParsingError, "--message (-m) and --file (-F) are mutually exclusive")
	}
	p.flags = slices.DeleteFunc(p.flags, func(f string) bool {
		name, _, _ := strings.Cut(f, "=")
		return name == "--encoding" || name == "--editor-cmd" || name == "--force-log" || name == "--message" || name == "--file" && command != "propset"
	})
	p.flags = normalizeDepth(command, p.flags)
	if command != "log" && command != "mergeinfo" && command != "status" && command != "proplist" && slices.Contains(p.flags, "--quiet") {
		p.options.quiet = true
		p.flags = slices.DeleteFunc(p.flags, func(f string) bool { return f == "--quiet" })
	}
	if len(p.flags) > 0 || p.terminated {
		p.flags = append(p.flags, "--")
	}
	return nil
}

func (p *optionParser) applyFlags(command string, stdin io.Reader) error {
	for _, f := range p.flags {
		if err := p.apply(command, f, stdin); err != nil {
			return err
		}
	}
	return nil
}

func (p *optionParser) apply(command, flag string, stdin io.Reader) error {
	name, value, _ := strings.Cut(flag, "=")
	switch name {
	case "--changelist":
		if command == "info" && value == "" {
			return svn.NewError(svn.ErrCLArgParsingError, "Changelist names must not be empty")
		}
	case "--x-viewspec":
		if value != "classic" && value != "svn11" {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' is not a valid --x-viewspec value", value))
		}
	case "--revision":
		return checkRevisionArgument(value)
	case "--change":
		_, err := parseChangeRanges([]string{value})
		return err
	case "--depth", "--set-depth":
		return checkDepth(value, name == "--set-depth")
	case "--accept":
		if _, err := parseAccept(value); err != nil && !slices.Contains([]string{"edit", "e", "launch", "l", "recommended", "r"}, value) {
			return err
		}
	case "--show-revs":
		if value != "merged" && value != "eligible" {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' is not a valid --show-revs value", value))
		}
	case "--store-pristine":
		_, err := parseStorePristine(value)
		return err
	case "--limit":
		_, err := parseLogLimit(value)
		return err
	case "--strip":
		_, err := parseStripCount(value)
		return err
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
		return checkRevpropArgument(command, value)
	}
	return nil
}

func checkDepth(value string, exclude bool) error {
	depth, err := svn.ParseDepth(value)
	if err == nil && depth != svn.DepthUnknown && (exclude || depth != svn.DepthExclude) {
		return nil
	}
	first := ""
	if exclude {
		first = "'exclude', "
	}
	return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' is not a valid depth; try %s'empty', 'files', 'immediates', or 'infinity'", value, first))
}

func (p *optionParser) readTargets(stdin io.Reader, name string) error {
	data, err := readInput(stdin, name)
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

func checkRevisionArgument(value string) error {
	r, err := svn.ParseRevisionRange(value)
	if err != nil || r.Start.Kind == svn.RevisionWorking || r.End.Kind == svn.RevisionWorking {
		return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Syntax error in revision argument '%s'", value))
	}
	return nil
}

func checkRevpropArgument(command, value string) error {
	if value == "" {
		return svn.NewError(svn.ErrCLArgParsingError, "Revision property pair is empty")
	}
	name, _, _ := strings.Cut(value, "=")
	if command == "log" {
		if !props.ValidPropertyName(name) {
			return invalidPropertyName(name)
		}
		return nil
	}
	if strings.HasPrefix(name, "svn:") {
		return svn.NewError(svn.ErrClientPropertyName, "Standard properties can't be set explicitly as revision properties")
	}
	return nil
}

// normalizeDepth replaces all depth options by the one that counts: the last one, but
// --non-recursive goes before all others.
func normalizeDepth(command string, flags []string) []string {
	depth, nonRecursive := "", false
	rest := slices.DeleteFunc(flags, func(f string) bool {
		switch {
		case f == "--recursive":
			depth = "--depth=infinity"
		case f == "--non-recursive":
			nonRecursive = true
		case strings.HasPrefix(f, "--depth="):
			depth = f
		default:
			return false
		}
		return true
	})
	if nonRecursive {
		depth = "--depth=" + nonRecursiveDepth(command)
	}
	if depth != "" {
		rest = append(rest, depth)
	}
	return rest
}

// checkExclusive rejects options that would silently replace each other.
func checkExclusive(command string, flags []string) error {
	if command == "log" {
		return checkLogOptions(flags)
	}
	revisions, depth, setDepth := 0, false, false
	for _, f := range flags {
		name, value, _ := strings.Cut(f, "=")
		switch name {
		case "--revision":
			revisions++
		case "--change":
			revisions += len(strings.FieldsFunc(value, isChangeSeparator))
		case "--depth", "--recursive", "--non-recursive":
			depth = true
		case "--set-depth":
			setDepth = true
		}
	}
	if revisions > 1 && command != "merge" {
		return svn.NewError(svn.ErrCLArgParsingError, "Multiple revision arguments encountered; can't specify -c twice, or both -c and -r")
	}
	if depth && setDepth {
		return svn.NewError(svn.ErrCLArgParsingError, "--depth and --set-depth are mutually exclusive")
	}
	return nil
}

func nonRecursiveDepth(command string) string {
	switch command {
	case "status":
		return "immediates"
	case "add", "commit", "revert":
		return "empty"
	default:
		return "files"
	}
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

// targetRules says what a command accepts as targets.
type targetRules struct {
	local       bool // no URLs
	homogeneous bool // all URLs or all paths
	noPeg       bool // no peg revisions
	parsePeg    bool // a peg revision must be valid
	noWorking   bool // reject the library-only WORKING peg
}

// Normalize all operands before acting on the first one (svn/util.c).
func validateTargets(command string, targets, flags []string) error {
	rules, targets, err := commandTargets(command, targets, flags)
	if err != nil {
		return err
	}
	if rules.homogeneous && !sameKind(targets) {
		err = svn.NewError(svn.ErrIllegalTarget, "Cannot mix repository and working copy targets")
		if command == "lock" || command == "unlock" {
			return svn.Wrap(svn.ErrCLArgParsingError, "", err)
		}
		return err
	}
	if err = checkLocalMessage(command, targets, flags); err != nil {
		return err
	}
	// Ordered reads parse pegs lazily unless ^/ needs the other roots first.
	needRoot := (command == "cat" || command == "list" || command == "blame") && slices.ContainsFunc(targets, func(t string) bool { return strings.HasPrefix(t, "^/") })
	for i, t := range targets {
		if needRoot {
			rules.parsePeg = !strings.HasPrefix(t, "^/")
		}
		if targets[i], err = rules.normalizeTarget(command, t); err != nil {
			return err
		}
	}
	return nil
}

func (r targetRules) normalizeTarget(command, t string) (string, error) {
	if r.local && isURL(t) {
		err := svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' is not a local path", strings.TrimSuffix(t, "/")))
		if command == "commit" {
			return t, svn.Wrap(err.Code, "Commit targets must be local paths", err)
		}
		return t, err
	}
	if err := checkControlCharacters(command, t); err != nil {
		return t, err
	}
	target, err := r.trimPeg(t)
	// Root discovery still needs the escape on literal URLs.
	if r.noPeg && isURL(t) {
		target = svnpath.CanonicalizePegTarget(t)
	}
	return target, err
}

// targetOperands returns the part of a parsed command line that names targets.
func targetOperands(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	command, operands := canonicalCommand(args[0]), args[1:]
	fromFile := false
	if i := slices.Index(operands, "--"); i >= 0 { // parseOptions ends the flags, if any, with it
		fromFile = slices.ContainsFunc(operands[:i], func(f string) bool { return strings.HasPrefix(f, "--file=") })
		operands = operands[i+1:]
	}
	skip := 0
	switch {
	case command == "help":
		return nil
	case command == "propset" && !fromFile:
		skip = 2
	case strings.HasPrefix(command, "prop") && command != "proplist", command == "changelist", command == "patch":
		skip = 1
	}
	return operands[min(skip, len(operands)):]
}

func literalURLCommand(command string) bool {
	switch command {
	case "delete", "mkdir", "lock", "unlock":
		return true
	}
	return false
}

// commandTargets returns the operands to check, none if the command checks its own.
func commandTargets(command string, targets, flags []string) (targetRules, []string, error) {
	if literalURLCommand(command) {
		return targetRules{homogeneous: true, noPeg: true}, targets, nil
	}
	switch command {
	case "changelist":
		if !slices.Contains(flags, "--remove") && len(targets) > 0 {
			targets = targets[1:]
		}
		return targetRules{local: true, noPeg: true}, targets, nil
	case "status": // Check pegs after opening the XML document, before visiting any target.
		return targetRules{local: true}, targets, nil
	case "add", "commit", "cleanup", "resolve", "resolved", "revert", "update", "upgrade":
		return targetRules{local: true, noPeg: true}, targets, nil
	case "info": // Validate each peg only after the output options and preceding targets.
		return targetRules{}, targets, nil
	case "cat", "list", "blame":
		return targetRules{noWorking: true}, targets, nil
	case "log":
		return targetRules{parsePeg: true}, targets, nil
	case "diff":
		return targetRules{homogeneous: len(targets) > 2}, targets, nil
	case "copy", "move":
		if len(targets) < 2 {
			return targetRules{}, nil, nil
		}
		if !sameKind(targets[:len(targets)-1]) {
			return targetRules{}, nil, svn.NewError(svn.ErrUnsupportedFeature, "Cannot mix repository and working copy sources")
		}
		return targetRules{}, targets, nil
	case "relocate", "switch", "export":
		start := 1
		if command == "relocate" || slices.Contains(flags, "--relocate") {
			start = 2
		}
		return targetRules{local: true, noPeg: command == "export"}, targets[min(start, len(targets)):], nil
	case "import":
		if len(targets) != 2 {
			return targetRules{}, nil, nil
		}
		if allLocal(targets) {
			return targetRules{}, nil, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid URL '%s'", targets[1]))
		}
		return targetRules{local: true}, targets[:1], nil
	default:
		return targetRules{}, nil, nil
	}
}

func sameKind(targets []string) bool {
	return allURLs(targets) || allLocal(targets)
}

func allLocal(targets []string) bool {
	return !slices.ContainsFunc(targets, isURL)
}

func checkLocalMessage(command string, targets, flags []string) error {
	if command != "delete" && command != "mkdir" && command != "move" && command != "copy" {
		return nil
	}
	if len(targets) == 0 || isURL(targets[len(targets)-1]) {
		return nil
	}
	for _, f := range flags {
		if strings.HasPrefix(f, "--message=") || strings.HasPrefix(f, "--with-revprop=") || strings.HasPrefix(f, "--file=") {
			return svn.NewError(svn.ErrCLUnnecessaryLogMessage, "Local, non-commit operations do not take a log message or revision properties")
		}
	}
	return nil
}

func checkControlCharacters(command, target string) error {
	if command != "add" && command != "mkdir" && command != "copy" && command != "move" {
		return nil
	}
	path := target
	if isURL(target) {
		if decoded, err := url.PathUnescape(target); err == nil {
			path = decoded
		}
	}
	for _, c := range path {
		if c < 32 || c == 127 {
			return svn.NewError(svn.ErrFSPathSyntax, fmt.Sprintf("Invalid control character '0x%02x' in path '%s'", c, strings.ReplaceAll(path, string(c), fmt.Sprintf("\\%03o", c))))
		}
	}
	return nil
}

// Validate the entire list before processing any target.
func trimUnpeggedTargets(targets []string) error {
	for i, target := range targets {
		path, err := (targetRules{noPeg: true}).trimPeg(target)
		if err != nil {
			return err
		}
		targets[i] = path
	}
	return nil
}

// trimPeg checks the peg revision. It removes an empty one if the command takes none.
func (r targetRules) trimPeg(t string) (string, error) {
	t = svnpath.CanonicalizePegTarget(t)
	at := strings.LastIndexByte(t, '@')
	if at < 0 || at < strings.LastIndexByte(filepath.ToSlash(t), '/') {
		return t, nil
	}
	if at == 0 {
		return t, svn.NewError(svn.ErrBadFilename, fmt.Sprintf("'%s' is just a peg revision. Maybe try '%s@' instead?", t, t))
	}
	empty := at == len(t)-1
	if r.noPeg {
		if !empty {
			return t, svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s': a peg revision is not allowed here", canonicalPegTarget(t, at)))
		}
		return t[:at], nil
	}
	if r.parsePeg && !empty {
		if _, peg, err := client.SplitPegTarget(t); err != nil || peg.Kind == svn.RevisionUnspecified || r.noWorking && peg.Kind == svn.RevisionWorking {
			return t, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Syntax error parsing peg revision '%s'", t[at+1:]))
		}
	}
	return t, nil
}

func makeCallbacks(options globalOptions, stdin io.Reader, _, stderr io.Writer) (*ra.Callbacks, error) {
	if options.forceInteractive && options.nonInteractive {
		return nil, svn.NewError(svn.ErrCLArgParsingError, "--non-interactive and --force-interactive are mutually exclusive")
	}
	input, _ := stdin.(*os.File)
	interactive := !options.nonInteractive && (options.forceInteractive || input != nil && term.IsTerminal(int(input.Fd())))
	if interactive && options.trustFailures != "" {
		return nil, svn.NewError(svn.ErrCLArgParsingError, "--trust-server-cert-failures requires --non-interactive")
	}
	if err := options.readPassword(stdin, interactive); err != nil {
		return nil, err
	}
	configuration, err := loadConfig(options, stderr)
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
		setPrompts(&baton.Prompt, stdin, stderr)
	}
	if options.trustFailures != "" {
		acceptedFailures, err := parseTrustFailures(options.trustFailures)
		if err != nil {
			return nil, err
		}
		baton.Prompt.SSLServerTrust = acceptFailures(acceptedFailures)
	}
	return &ra.Callbacks{Auth: baton, Config: configuration}, nil
}

func setPrompts(prompt *auth.Prompt, stdin io.Reader, stderr io.Writer) {
	if input, ok := stdin.(*os.File); !ok || input == nil || !term.IsTerminal(int(input.Fd())) {
		stdin = bufio.NewReader(stdin)
	}
	prompt.Simple = simplePrompt(stdin, stderr)
	prompt.SSHServerTrust = sshServerTrustPrompt(stdin, stderr)
	prompt.SSLServerTrust = sslServerTrustPrompt(stdin, stderr)
	prompt.AllowPlaintext = plaintextPrompt(stdin, stderr)
}

func (options *globalOptions) readPassword(stdin io.Reader, interactive bool) error {
	if !options.passwordStdin {
		return nil
	}
	if interactive {
		return svn.NewError(svn.ErrCLArgParsingError, "--password-from-stdin requires --non-interactive")
	}
	password, err := readLine(stdin)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	options.password, options.passwordSet = password, true
	return nil
}

func loadConfig(options globalOptions, stderr io.Writer) (*config.Config, error) {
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
		if err = configuration.ApplyOverride(override); err != nil {
			return nil, err
		}
	}
	return configuration, nil
}

// acceptFailures trusts a certificate that has no other failures than the accepted ones.
func acceptFailures(accepted uint32) func(context.Context, string, uint32, string, bool) (*auth.Credentials, error) {
	return func(_ context.Context, _ string, failures uint32, _ string, _ bool) (*auth.Credentials, error) {
		if failures&^accepted != 0 {
			return nil, svn.NewError(svn.ErrAuthnCredsUnavailable, "server certificate has unaccepted failures")
		}
		return &auth.Credentials{Failures: failures}, nil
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
	for name := range strings.SplitSeq(value, ",") {
		name = strings.TrimSpace(name)
		failure, ok := known[name]
		if !ok {
			return 0, fmt.Errorf("invalid certificate failure %q", name)
		}
		failures |= failure
	}
	return failures, nil
}

func sslServerTrustPrompt(stdin io.Reader, stderr io.Writer) func(context.Context, string, uint32, string, bool) (*auth.Credentials, error) {
	return func(_ context.Context, realm string, failures uint32, certificate string, maySave bool) (*auth.Credentials, error) {
		der, err := base64.StdEncoding.DecodeString(certificate)
		if err != nil {
			return nil, fmt.Errorf("decode server certificate: %w", err)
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

// plaintextPrompt asks once for each realm.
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
