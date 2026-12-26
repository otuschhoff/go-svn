package config

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Config holds the client settings from the config and servers files.
type Config struct {
	directory string
	files     map[string]*Document
}

// Document stores an INI file with its original formatting and comments.
type Document struct {
	lines  []line
	values map[string]map[string]string
}

type line struct {
	raw          string
	ending       string
	section      string
	option       string
	continuation bool
	removed      bool
}

const (
	maxConfigBytes   = 16 << 20
	maxExpandedBytes = 1 << 20
	decimalBase      = 10
	int64BitSize     = 64

	fileConfig       = "config"
	fileServers      = "servers"
	sectionGroups    = "groups"
	sectionGlobal    = "global"
	sectionDefault   = "default"
	sectionAutoProps = "auto-props"
	utf8BOM          = "\ufeff"
	interpPrefix     = "%("
	interpSuffix     = ")s"
)

// ErrConfigTooLarge is returned when a configuration file exceeds maxConfigBytes.
var ErrConfigTooLarge = errors.New("config exceeds maximum size")

var (
	errNilReader                 = errors.New("nil config reader")
	errNilWriter                 = errors.New("nil config writer")
	errNilDocument               = errors.New("nil config document")
	errConfigNotRegular          = errors.New("config path is not a regular file")
	errSectionHeaderUnterminated = errors.New("section header must end with ']'")
	errEmptySectionName          = errors.New("empty section name")
	errEmptyOptionName           = errors.New("empty option name")
)

// Parse reads a Subversion INI file, preserving physical lines for Write.
func Parse(reader io.Reader) (*Document, error) {
	if reader == nil {
		return nil, errNilReader
	}
	document := &Document{values: make(map[string]map[string]string)}
	data, err := io.ReadAll(io.LimitReader(reader, maxConfigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if len(data) > maxConfigBytes {
		return nil, fmt.Errorf("%w (%d bytes)", ErrConfigTooLarge, maxConfigBytes)
	}
	section := ""
	currentOption := ""
	for index, physical := range splitPhysicalLines(string(data)) {
		raw := physical.raw
		logical := strings.ReplaceAll(raw, "\r", "")
		if index == 0 {
			logical = strings.TrimPrefix(logical, utf8BOM)
		}
		trimmed := strings.TrimSpace(logical)
		entry := line{raw: raw, ending: physical.ending, section: section}
		switch {
		case trimmed == "", strings.HasPrefix(logical, "#"):
			// Blank lines and comments end any continuation.
		case logical[0] == ' ' || logical[0] == '\t':
			if currentOption == "" {
				return nil, fmt.Errorf("option expected at continuation %q", raw)
			}
			document.values[section][currentOption] += " " + trimmed
			entry.option, entry.continuation = currentOption, true
		case strings.HasPrefix(trimmed, ";"):
			return nil, fmt.Errorf("invalid comment line %q", raw)
		case strings.HasPrefix(logical, "["):
			entry.section, err = parseSection(logical)
		default:
			entry.option, err = document.parseOption(section, logical, raw)
		}
		if err != nil {
			return nil, err
		}
		document.lines = append(document.lines, entry)
		section, currentOption = entry.section, entry.option
	}
	return document, nil
}

func parseSection(logical string) (string, error) {
	end := strings.IndexByte(logical, ']')
	if end < 0 {
		return "", errSectionHeaderUnterminated
	}
	section := normalize(logical[1:end])
	if section == "" {
		return "", errEmptySectionName
	}
	return section, nil
}

func (document *Document) parseOption(section, logical, raw string) (string, error) {
	name, value, ok := cutOption(logical)
	if !ok || section == "" {
		return "", fmt.Errorf("invalid option line %q", raw)
	}
	name = normalize(name)
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return "", errEmptyOptionName
	}
	document.storeValue(section, name, strings.TrimSpace(value))
	return name, nil
}

//nolint:gochecknoglobals // pre-parsed immutable embedded INI templates cloned by New
var parsedDefaultTemplates = sync.OnceValues(func() (*Document, *Document) {
	cfg, cfgErr := Parse(strings.NewReader(DefaultConfig))
	if cfgErr != nil || cfg == nil {
		cfg = &Document{values: make(map[string]map[string]string)}
	}
	srv, srvErr := Parse(strings.NewReader(DefaultServers))
	if srvErr != nil || srv == nil {
		srv = &Document{values: make(map[string]map[string]string)}
	}
	return cfg, srv
})

func (document *Document) clone() *Document {
	if document == nil {
		return &Document{values: make(map[string]map[string]string)}
	}
	copied := &Document{
		lines:  slices.Clone(document.lines),
		values: make(map[string]map[string]string, len(document.values)),
	}
	for section, entries := range document.values {
		copied.values[section] = maps.Clone(entries)
	}
	return copied
}

// New returns a fresh Config populated from the embedded default templates.
func New() *Config {
	cfg, srv := parsedDefaultTemplates()
	return &Config{files: map[string]*Document{fileConfig: cfg.clone(), fileServers: srv.clone()}}
}

// DefaultDirectory returns the current user's platform-specific Subversion configuration directory.
func DefaultDirectory() (string, error) {
	if runtime.GOOS == "windows" {
		root, err := os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("locate user configuration directory: %w", err)
		}
		return filepath.Join(root, "Subversion"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate user home directory: %w", err)
	}
	return filepath.Join(home, ".subversion"), nil
}

// Load reads config and servers from configDir, or DefaultDirectory if empty.
// Missing files retain their embedded defaults.
func Load(configDir string) (*Config, error) {
	if configDir == "" {
		var err error
		configDir, err = DefaultDirectory()
		if err != nil {
			return nil, err
		}
	}
	result := New()
	result.directory = configDir
	for _, name := range [...]string{fileConfig, fileServers} {
		document, found, err := loadConfigFile(configDir, name)
		if err != nil {
			return nil, err
		}
		if found {
			result.files[name] = document
		}
	}
	return result, nil
}

func loadConfigFile(configDir, name string) (*Document, bool, error) {
	file, err := os.Open(filepath.Join(configDir, name)) //nolint:gosec // The caller selects the directory; both filenames are fixed here.
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", name, err)
	}
	info, statErr := file.Stat()
	if statErr != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("stat %s: %w", name, statErr)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, false, fmt.Errorf("read %s: %w", name, errConfigNotRegular)
	}
	document, parseErr := Parse(file)
	closeErr := file.Close()
	if parseErr != nil {
		return nil, false, fmt.Errorf("parse %s: %w", name, parseErr)
	}
	if closeErr != nil {
		return nil, false, fmt.Errorf("close %s: %w", name, closeErr)
	}
	return document, true, nil
}

// Directory reports the directory passed to Load, or "" for in-memory config.
func (config *Config) Directory() string {
	if config == nil {
		return ""
	}
	return config.directory
}

// File returns the editable document named config or servers, or nil if unknown.
func (config *Config) File(name string) *Document {
	if config == nil {
		return nil
	}
	return config.files[normalize(name)]
}

// Get returns the expanded option from the config file, or fallback if unset.
func (config *Config) Get(section, option, fallback string) string {
	return config.GetFile(fileConfig, section, option, fallback)
}

// GetFile looks up an option in a named file, using fallback if the file or option is absent.
func (config *Config) GetFile(file, section, option, fallback string) string {
	if config == nil {
		return fallback
	}
	document := config.files[normalize(file)]
	if document == nil {
		return fallback
	}
	return document.Get(section, option, fallback)
}

// Section returns a snapshot of the expanded option values.
func (document *Document) Section(section string) map[string]string {
	if document == nil {
		return make(map[string]string)
	}
	entries := document.values[normalize(section)]
	values := make(map[string]string, len(entries))
	for key := range entries {
		values[key] = document.Get(section, key, "")
	}
	return values
}

// Get expands an option in section, consulting DEFAULT before returning fallback.
func (document *Document) Get(section, option, fallback string) string {
	value, ok := document.Lookup(section, option)
	if !ok {
		return fallback
	}
	return value
}

// Lookup is like Get but reports whether the option is set (svn_config_get with a NULL default).
func (document *Document) Lookup(section, option string) (string, bool) {
	if document == nil {
		return "", false
	}
	section, option = normalize(section), normalize(option)
	value, ok := document.rawValue(section, option)
	if !ok {
		return "", false
	}
	if !strings.Contains(value, interpPrefix) {
		return value, true
	}
	expanded, valid := document.expand(section, value, map[string]bool{section + "\x00" + option: true}, make(map[string]string))
	if !valid {
		return "", true
	}
	return expanded, true
}

// GetBool reads a boolean option, using fallback for missing or empty values.
func (config *Config) GetBool(section, option string, fallback bool) (bool, error) {
	return ParseBool(config.Get(section, option, ""), fallback)
}

// ParseBool accepts yes/no, true/false, on/off and 1/0, using fallback for an empty value.
func ParseBool(value string, fallback bool) (bool, error) {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if trimmed == "" {
		return fallback, nil
	}
	switch trimmed {
	case "yes", "true", "on", "1":
		return true, nil
	case "no", "false", "off", "0":
		return false, nil
	default:
		return fallback, fmt.Errorf("invalid boolean %q", value)
	}
}

// GetInt parses a decimal option, returning fallback for missing or empty values.
func (config *Config) GetInt(section, option string, fallback int64) (int64, error) {
	trimmed := strings.TrimSpace(config.Get(section, option, ""))
	if trimmed == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(trimmed, decimalBase, int64BitSize)
	if err != nil {
		return fallback, fmt.Errorf("invalid integer %q: %w", trimmed, err)
	}
	return parsed, nil
}

// GetList splits an option on commas and whitespace, or copies fallback if it is missing or empty.
func (config *Config) GetList(section, option string, fallback []string) []string {
	value := config.Get(section, option, "")
	if value == "" {
		return append([]string(nil), fallback...)
	}
	return strings.Fields(strings.ReplaceAll(value, ",", " "))
}

func (document *Document) storeValue(section, option, value string) {
	if document.values == nil {
		document.values = make(map[string]map[string]string)
	}
	if document.values[section] == nil {
		document.values[section] = make(map[string]string)
	}
	document.values[section][option] = value
}

// Set updates the last definition of an option or appends a new definition.
// Invalid section or option names (containing INI delimiters or line breaks)
// are ignored so Write cannot emit corrupt or injected INI syntax.
func (document *Document) Set(section, option, value string) {
	if document == nil {
		return
	}
	if strings.ContainsAny(section, "\r\n") || strings.ContainsAny(option, "\r\n") {
		return
	}
	section, option = normalize(section), normalize(option)
	if !validSectionName(section) || !validOptionName(option) {
		return
	}
	// Normalize multi-line values to INI continuation lines so Write -> Parse round-trips safely.
	stored, formatted := normalizeOptionValue(value)
	document.storeValue(section, option, stored)
	sectionFound := false
	insertAt := len(document.lines)
	for index := len(document.lines) - 1; index >= 0; index-- {
		item := &document.lines[index]
		if item.section != section {
			continue
		}
		if !sectionFound {
			sectionFound = true
			insertAt = index + 1
		}
		if item.option != option || item.continuation {
			continue
		}
		item.raw = replaceOptionValue(item.raw, formatted)
		for next := index + 1; next < len(document.lines) && document.lines[next].continuation && document.lines[next].section == section && document.lines[next].option == option; next++ {
			document.lines[next].removed = true
		}
		return
	}
	newLine := line{raw: option + " = " + formatted, ending: "\n", section: section, option: option}
	if !sectionFound {
		document.ensureNewlineBefore(len(document.lines))
		document.lines = append(document.lines,
			line{raw: "[" + section + "]", ending: "\n", section: section},
			newLine,
		)
		return
	}
	document.ensureNewlineBefore(insertAt)
	document.lines = slices.Insert(document.lines, insertAt, newLine)
}

func validSectionName(section string) bool {
	return section != "" && !strings.ContainsAny(section, "]\r\n\x00")
}

func validOptionName(option string) bool {
	if option == "" || strings.ContainsAny(option, " \t\r\n=:\x00") {
		return false
	}
	switch option[0] {
	case '[', '#', ';':
		return false
	}
	return true
}

func validAutoPropsOverrideKey(option string) bool {
	return option != "" && !strings.ContainsAny(option, " \t\r\n=:\x00")
}

func normalizeOptionValue(value string) (string, string) {
	if !strings.ContainsAny(value, "\r\n") {
		return value, value
	}
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	var stored, formatted strings.Builder
	stored.Grow(len(value))
	formatted.Grow(len(value) + 8)
	first := true
	for part := range strings.SplitSeq(value, "\n") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		if !first {
			stored.WriteByte(' ')
			formatted.WriteString("\n  ")
		}
		first = false
		stored.WriteString(trimmed)
		formatted.WriteString(trimmed)
	}
	return stored.String(), formatted.String()
}

// ApplyOverride applies a file:section:option=value assignment in memory.
func (config *Config) ApplyOverride(value string) error {
	if config == nil {
		return errNilDocument
	}
	file, rest, ok := strings.Cut(value, ":")
	if !ok {
		return fmt.Errorf("invalid config override %q", value)
	}
	section, assignment, ok := strings.Cut(rest, ":")
	if !ok {
		return fmt.Errorf("invalid config override %q", value)
	}
	option, optionValue, ok := strings.Cut(assignment, "=")
	if !ok || strings.ContainsAny(file, "\r\n") || strings.ContainsAny(section, "\r\n") || strings.ContainsAny(option, "\r\n") {
		return fmt.Errorf("invalid config override %q", value)
	}
	file = normalize(file)
	section = normalize(section)
	option = normalize(option)
	if (file != fileConfig && file != fileServers) || !validSectionName(section) {
		return fmt.Errorf("invalid config override %q", value)
	}
	document := config.files[file]
	if document == nil {
		return fmt.Errorf("config file %q is unavailable", file)
	}
	if validOptionName(option) {
		document.Set(section, option, optionValue)
		return nil
	}
	if file == fileConfig && section == sectionAutoProps && validAutoPropsOverrideKey(option) {
		// Keep glob keys like [ab]*.txt in memory only so Document.Write never emits an INI section header.
		stored, _ := normalizeOptionValue(optionValue)
		document.storeValue(section, option, stored)
		return nil
	}
	return fmt.Errorf("invalid config override %q", value)
}

// Write emits the document with edits, preserving untouched lines and their endings.
func (document *Document) Write(writer io.Writer) error {
	if document == nil {
		return errNilDocument
	}
	if writer == nil {
		return errNilWriter
	}
	for _, item := range document.lines {
		if item.removed {
			continue
		}
		if _, err := io.WriteString(writer, item.raw); err != nil {
			return err
		}
		if item.ending != "" {
			if _, err := io.WriteString(writer, item.ending); err != nil {
				return err
			}
		}
	}
	return nil
}

func (document *Document) ensureNewlineBefore(limit int) {
	for index := limit - 1; index >= 0; index-- {
		if document.lines[index].removed {
			continue
		}
		if document.lines[index].ending == "" {
			document.lines[index].ending = "\n"
		}
		return
	}
}

type physicalLine struct{ raw, ending string }

func splitPhysicalLines(value string) []physicalLine {
	if value == "" {
		return nil
	}
	var lines []physicalLine
	for len(value) > 0 {
		index := strings.IndexByte(value, '\n')
		if index < 0 {
			lines = append(lines, physicalLine{raw: value})
			break
		}
		raw, ending := value[:index], "\n"
		if before, ok := strings.CutSuffix(raw, "\r"); ok {
			raw, ending = before, "\r\n"
		}
		lines = append(lines, physicalLine{raw: raw, ending: ending})
		value = value[index+1:]
	}
	return lines
}

// Save writes the config document, excluding the separate servers file.
func (config *Config) Save(writer io.Writer) error {
	if config == nil {
		return errNilDocument
	}
	return config.files[fileConfig].Write(writer)
}

// ServerGroups lists groups matching host in servers file order.
func (config *Config) ServerGroups(host string) []string {
	if config == nil {
		return nil
	}
	document := config.files[fileServers]
	if document == nil {
		return nil
	}
	var groups []string
	seen := make(map[string]bool)
	for _, item := range document.lines {
		if item.section != sectionGroups || item.option == "" || item.continuation || seen[item.option] {
			continue
		}
		group, patterns := item.option, document.values[sectionGroups][item.option]
		for pattern := range strings.SplitSeq(patterns, ",") {
			if hostMatch(strings.TrimSpace(pattern), host) {
				groups = append(groups, group)
				seen[group] = true
				break
			}
		}
	}
	return groups
}

func firstServerGroup(document *Document, host string) string {
	for _, item := range document.lines {
		if item.section != sectionGroups || item.option == "" || item.continuation {
			continue
		}
		for pattern := range strings.SplitSeq(document.values[sectionGroups][item.option], ",") {
			if hostMatch(strings.TrimSpace(pattern), host) {
				return item.option
			}
		}
	}
	return ""
}

// ServerOption consults the first matching group, then global settings, then fallback.
func (config *Config) ServerOption(host, option, fallback string) string {
	if config == nil {
		return fallback
	}
	document := config.files[fileServers]
	if document == nil {
		return fallback
	}
	result := document.Get(sectionGlobal, option, fallback)
	if group := firstServerGroup(document, host); group != "" {
		result = document.Get(group, option, result)
	}
	return result
}

// expand resolves %(name)s interpolations with cycle detection, per-lookup
// DAG memoization, and a maxExpandedBytes output cap so nested expansions
// cannot trigger exponential CPU/memory amplification.
func (document *Document) expand(section, value string, seen map[string]bool, memo map[string]string) (string, bool) {
	var result strings.Builder
	for {
		start := strings.Index(value, interpPrefix)
		if start < 0 {
			if result.Len()+len(value) > maxExpandedBytes {
				return "", false
			}
			result.WriteString(value)
			break
		}
		end := strings.Index(value[start+len(interpPrefix):], interpSuffix)
		if end < 0 {
			if result.Len()+len(value) > maxExpandedBytes {
				return "", false
			}
			result.WriteString(value)
			break
		}
		end += start + len(interpPrefix)
		if result.Len()+start > maxExpandedBytes {
			return "", false
		}
		result.WriteString(value[:start])
		name := normalize(value[start+len(interpPrefix) : end])
		expanded, valid := document.resolveToken(section, name, value[start:end+len(interpSuffix)], seen, memo)
		if !valid || result.Len()+len(expanded) > maxExpandedBytes {
			return "", false
		}
		result.WriteString(expanded)
		value = value[end+len(interpSuffix):]
	}
	return result.String(), true
}

func (document *Document) resolveToken(section, name, literal string, seen map[string]bool, memo map[string]string) (string, bool) {
	key := section + "\x00" + name
	if cached, ok := memo[key]; ok {
		return cached, true
	}
	replacement, ok := document.rawValue(section, name)
	if !ok {
		return literal, true
	}
	if seen[key] {
		return "", false
	}
	seen[key] = true
	expanded, valid := document.expand(section, replacement, seen, memo)
	delete(seen, key)
	if valid {
		memo[key] = expanded
	}
	return expanded, valid
}

func (document *Document) rawValue(section, option string) (string, bool) {
	if value, ok := document.values[section][option]; ok {
		return value, true
	}
	if section != sectionDefault {
		value, ok := document.values[sectionDefault][option]
		return value, ok
	}
	return "", false
}

func cutOption(value string) (string, string, bool) {
	equals := strings.IndexByte(value, '=')
	colon := strings.IndexByte(value, ':')
	index := equals
	if index < 0 || colon >= 0 && colon < index {
		index = colon
	}
	if index < 0 {
		return "", "", false
	}
	return strings.TrimSpace(value[:index]), value[index+1:], true
}

func hostMatch(pattern, host string) bool {
	if pattern == "" {
		return false
	}
	pattern, host = strings.ToLower(pattern), strings.ToLower(host)
	matched, err := path.Match(pattern, host)
	return err == nil && matched
}

func replaceOptionValue(raw, value string) string {
	separator := strings.IndexAny(raw, "=:")
	if separator < 0 {
		return normalize(raw) + " = " + value
	}
	prefix := raw[:separator+1]
	spaces := raw[separator+1:]
	spaces = spaces[:len(spaces)-len(strings.TrimLeft(spaces, " \t"))]
	return prefix + spaces + value
}

func normalize(value string) string { return strings.ToLower(strings.TrimSpace(value)) }
