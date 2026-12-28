package authz

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	space               = " \t\v\f\r\n"
	sectionGroups       = "groups"
	sectionAliases      = "aliases"
	authzFileName       = "authz"
	globalGroupsLabel   = "global groups"
	utf8BOM             = "\ufeff"
	maxAuthzStreamBytes = 64 << 20
	authzReaderBufBytes = 4 << 10
)

//nolint:gochecknoglobals // immutable empty reader used to detach pooled authz bufio.Readers
var emptyAuthzReader = strings.NewReader("")

//nolint:gochecknoglobals // process-wide sync.Pool reusing 4 KiB authz stream bufio.Readers
var authzReaderPool = sync.Pool{
	New: func() any { return bufio.NewReaderSize(emptyAuthzReader, authzReaderBufBytes) },
}

func acquireAuthzReader(r io.Reader) *bufio.Reader {
	if br, ok := authzReaderPool.Get().(*bufio.Reader); ok && br != nil {
		br.Reset(r)
		return br
	}
	return bufio.NewReaderSize(r, authzReaderBufBytes)
}

func releaseAuthzReader(br *bufio.Reader) {
	if br == nil || br.Size() != authzReaderBufBytes {
		return
	}
	br.Reset(emptyAuthzReader)
	authzReaderPool.Put(br)
}

type location struct {
	file string
	line int
}

func (l location) wrap(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: line %d: %w", l.file, l.line, err)
}

func invalid(format string, args ...any) *svn.Error {
	return svn.NewError(svn.ErrAuthzInvalidConfig, fmt.Sprintf(format, args...))
}

func malformed(msg string) *svn.Error { return svn.NewError(svn.ErrMalformedFile, msg) }

type fileParser struct {
	*parser
	*pendingOption
	global bool
	seen   map[string]bool
}

type pendingOption struct {
	section string
	name    string
	start   location
	value   strings.Builder
}

// Ported from subversion/libsvn_subr/config_file.c (1.15.0): svn_config__parse_stream,
// parse_section_name, parse_option, parse_value_continuation_lines.
// Unlike config.Document we need every occurrence, in order, with original case.
func (p *parser) parseFile(src io.Reader, global bool) error {
	file := authzFileName
	if global {
		file = globalGroupsLabel
	}
	f := fileParser{parser: p, global: global, seen: make(map[string]bool), pendingOption: &pendingOption{}}
	lr := &io.LimitedReader{R: src, N: maxAuthzStreamBytes + 1}
	r := acquireAuthzReader(lr)
	defer releaseAuthzReader(r)
	for n := 1; ; n++ {
		loc := location{file, n}
		line, err := r.ReadString('\n')
		if lr.N <= 0 {
			return loc.wrap(malformed("Authz stream exceeds maximum size"))
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return loc.wrap(err)
		}
		if len(line) == 0 {
			return f.flush()
		}
		if err := f.parseLine(line, loc); err != nil {
			return err
		}
	}
}

func (f *fileParser) parseLine(line string, loc location) error {
	line = strings.TrimLeft(line, "\r")
	if loc.line == 1 {
		line = strings.TrimPrefix(line, utf8BOM)
	}
	trimmed := strings.TrimLeft(line, space)
	indented := len(trimmed) != len(line)
	if f.start.line != 0 && indented && trimmed != "" {
		f.value.WriteByte(' ')
		f.value.WriteString(strings.TrimRight(trimmed, space))
		return nil
	}
	if err := f.flush(); err != nil {
		return err
	}
	if trimmed == "" {
		return nil
	}
	return loc.wrap(f.startLine(trimmed, indented, loc))
}

func (f *fileParser) flush() error {
	if f.start.line == 0 {
		return nil
	}
	err := f.add(f.section, f.name, f.value.String(), f.start, f.global)
	f.value.Reset()
	f.start.line = 0
	return err
}

func (f *fileParser) startLine(line string, indented bool, loc location) error {
	switch line[0] {
	case '#':
		if indented {
			return malformed("Comment must start in the first column")
		}
		return nil
	case '[':
		if indented {
			return malformed("Section header must start in the first column")
		}
		header, _, _ := strings.Cut(line[1:], "\x00")
		section, _, ok := strings.Cut(header, "]")
		if !ok {
			return malformed("Section header must end with ']'")
		}
		f.section = section
		return f.open(section, loc.file)
	}
	if f.section == "" {
		return malformed("Section header expected")
	}
	if indented {
		return malformed("Option expected")
	}
	sep := strings.IndexAny(line, ":=\x00")
	if sep < 0 || line[sep] == 0 {
		return malformed("Option must end with ':' or '='")
	}
	f.name = strings.TrimRight(line[:sep], space)
	f.start = loc
	f.value.WriteString(strings.Trim(line[sep+1:], space))
	return nil
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): check_open_section, groups_open_section, rules_open_section
func (f *fileParser) open(section, file string) error {
	if f.seen[section] {
		return invalid("Section appears more than once in the %s file: [%s]", file, section)
	}
	f.seen[section] = true
	if section == sectionGroups {
		return nil
	}
	if f.global {
		return invalid("Section is not valid in the global group file: [%s]", section)
	}
	if section == sectionAliases {
		return nil
	}
	return f.openRule(section)
}
