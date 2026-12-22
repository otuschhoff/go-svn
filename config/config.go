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

const maxConfigBytes = 16 << 20

// ErrConfigTooLarge is returned when a configuration file exceeds maxConfigBytes.
var ErrConfigTooLarge = errors.New("config exceeds maximum size")

var (
	errSectionHeaderUnterminated = errors.New("section header must end with ']'")
	errEmptySectionName          = errors.New("empty section name")
	errEmptyOptionName           = errors.New("empty option name")
)

// Parse reads a Subversion INI file, preserving physical lines for Write.
func Parse(reader io.Reader) (*Document, error) {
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
			logical = strings.TrimPrefix(logical, "\ufeff")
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
	return &Config{files: map[string]*Document{"config": cfg.clone(), "servers": srv.clone()}}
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
	for _, name := range []string{"config", "servers"} {
		file, err := os.Open(filepath.Join(configDir, name)) //nolint:gosec // The caller selects the directory; both filenames are fixed here.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", name, err)
		}
		document, parseErr := Parse(file)
		closeErr := file.Close()
		if parseErr != nil {
			return nil, fmt.Errorf("parse %s: %w", name, parseErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close %s: %w", name, closeErr)
		}
		result.files[name] = document
	}
	return result, nil
}

// Directory reports the directory passed to Load, or "" for in-memory config.
func (config *Config) Directory() string { return config.directory }

// File returns the editable document named config or servers, or nil if unknown.
func (config *Config) File(name string) *Document { return config.files[normalize(name)] }

// Get returns the expanded option from the config file, or fallback if unset.
func (config *Config) Get(section, option, fallback string) string {
	return config.GetFile("config", section, option, fallback)
}

// GetFile looks up an option in a named file, using fallback if the file or option is absent.
func (config *Config) GetFile(file, section, option, fallback string) string {
	document := config.files[normalize(file)]
	if document == nil {
		return fallback
	}
	return document.Get(section, option, fallback)
}

// Section returns a snapshot of the expanded option values.
func (document *Document) Section(section string) map[string]string {
	values := make(map[string]string)
	for key := range document.values[normalize(section)] {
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
	section, option = normalize(section), normalize(option)
	value, ok := document.rawValue(section, option)
	if !ok {
		return "", false
	}
	expanded, valid := document.expand(section, value, map[string]bool{section + "\x00" + option: true})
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
	if value == "" {
		return fallback, nil
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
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
	value := config.Get(section, option, "")
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return fallback, fmt.Errorf("invalid integer %q: %w", value, err)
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
	if document.values[section] == nil {
		document.values[section] = make(map[string]string)
	}
	document.values[section][option] = value
}

// Set updates the last definition of an option or appends a new definition.
func (document *Document) Set(section, option, value string) {
	section, option = normalize(section), normalize(option)
	document.storeValue(section, option, value)
	sectionFound := false
	for index := len(document.lines) - 1; index >= 0; index-- {
		item := &document.lines[index]
		if item.section != section {
			continue
		}
		sectionFound = true
		if item.option != option || item.continuation {
			continue
		}
		item.raw = replaceOptionValue(item.raw, value)
		for next := index + 1; next < len(document.lines) && document.lines[next].continuation && document.lines[next].section == section && document.lines[next].option == option; next++ {
			document.lines[next].removed = true
		}
		return
	}
	if !sectionFound {
		document.ensureTrailingNewline()
		document.lines = append(document.lines, line{raw: "[" + section + "]", ending: "\n", section: section})
	}
	document.ensureTrailingNewline()
	document.lines = append(document.lines, line{raw: option + " = " + value, ending: "\n", section: section, option: option})
}

// ApplyOverride applies a file:section:option=value assignment in memory.
func (config *Config) ApplyOverride(value string) error {
	file, rest, ok := strings.Cut(value, ":")
	if !ok {
		return fmt.Errorf("invalid config override %q", value)
	}
	section, assignment, ok := strings.Cut(rest, ":")
	if !ok {
		return fmt.Errorf("invalid config override %q", value)
	}
	option, optionValue, ok := strings.Cut(assignment, "=")
	file = normalize(file)
	if !ok || file != "config" && file != "servers" {
		return fmt.Errorf("invalid config override %q", value)
	}
	document := config.files[file]
	if document == nil {
		return fmt.Errorf("config file %q is unavailable", file)
	}
	document.Set(section, option, optionValue)
	return nil
}

// Write emits the document with edits, preserving untouched lines and their endings.
func (document *Document) Write(writer io.Writer) error {
	for _, item := range document.lines {
		if item.removed {
			continue
		}
		if _, err := io.WriteString(writer, item.raw+item.ending); err != nil {
			return err
		}
	}
	return nil
}

func (document *Document) ensureTrailingNewline() {
	if len(document.lines) > 0 && document.lines[len(document.lines)-1].ending == "" {
		document.lines[len(document.lines)-1].ending = "\n"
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
		if strings.HasSuffix(raw, "\r") {
			raw, ending = strings.TrimSuffix(raw, "\r"), "\r\n"
		}
		lines = append(lines, physicalLine{raw: raw, ending: ending})
		value = value[index+1:]
	}
	return lines
}

// Save writes the config document, excluding the separate servers file.
func (config *Config) Save(writer io.Writer) error { return config.files["config"].Write(writer) }

// ServerGroups lists groups matching host in servers file order.
func (config *Config) ServerGroups(host string) []string {
	document := config.files["servers"]
	if document == nil {
		return nil
	}
	var groups []string
	seen := make(map[string]bool)
	for _, item := range document.lines {
		if item.section != "groups" || item.option == "" || item.continuation || seen[item.option] {
			continue
		}
		group, patterns := item.option, document.values["groups"][item.option]
		for _, pattern := range strings.Split(patterns, ",") {
			if hostMatch(strings.TrimSpace(pattern), host) {
				groups = append(groups, group)
				seen[group] = true
				break
			}
		}
	}
	return groups
}

// ServerOption consults the first matching group, then global settings, then fallback.
func (config *Config) ServerOption(host, option, fallback string) string {
	document := config.files["servers"]
	if document == nil {
		return fallback
	}
	result := document.Get("global", option, fallback)
	groups := config.ServerGroups(host)
	if len(groups) > 0 {
		result = document.Get(groups[0], option, result)
	}
	return result
}

func (document *Document) expand(section, value string, seen map[string]bool) (string, bool) {
	var result strings.Builder
	for {
		start := strings.Index(value, "%(")
		if start < 0 {
			result.WriteString(value)
			break
		}
		end := strings.Index(value[start+2:], ")s")
		if end < 0 {
			result.WriteString(value)
			break
		}
		end += start + 2
		result.WriteString(value[:start])
		name := normalize(value[start+2 : end])
		replacement, ok := document.rawValue(section, name)
		key := section + "\x00" + name
		switch {
		case !ok:
			result.WriteString(value[start : end+2])
		case seen[key]:
			return "", false
		default:
			seen[key] = true
			expanded, valid := document.expand(section, replacement, seen)
			delete(seen, key)
			if !valid {
				return "", false
			}
			result.WriteString(expanded)
		}
		value = value[end+2:]
	}
	return result.String(), true
}

func (document *Document) rawValue(section, option string) (string, bool) {
	if value, ok := document.values[section][option]; ok {
		return value, true
	}
	if section != "default" {
		value, ok := document.values["default"][option]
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
	pattern, host = strings.ToLower(pattern), strings.ToLower(host)
	matched, err := path.Match(pattern, host)
	return err == nil && matched
}

func replaceOptionValue(raw, value string) string {
	name, _, ok := cutOption(raw)
	if !ok {
		return normalize(name) + " = " + value
	}
	separator := strings.IndexAny(raw, "=:")
	prefix := raw[:separator+1]
	spaces := raw[separator+1:]
	spaces = spaces[:len(spaces)-len(strings.TrimLeft(spaces, " \t"))]
	return prefix + spaces + value
}

func normalize(value string) string { return strings.ToLower(strings.TrimSpace(value)) }
