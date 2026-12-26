package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	maxCLIInputBytes = 64 << 20
	maxASCIIRune     = rune(127)
	maxLatin1Rune    = rune(255)
)

func readInput(stdin io.Reader, name string) ([]byte, error) {
	if name == "-" {
		if stdin == nil {
			return nil, nil
		}
		data, err := io.ReadAll(io.LimitReader(stdin, maxCLIInputBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		if len(data) > maxCLIInputBytes {
			return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("standard input exceeds %d bytes", maxCLIInputBytes))
		}
		return data, nil
	}
	data, err := svnio.ReadFileLimit(name, maxCLIInputBytes)
	if errors.Is(err, svnio.ErrFileTooLarge) {
		return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("input file '%s' exceeds %d bytes", name, maxCLIInputBytes))
	}
	verb := "open"
	if pathErr, ok := errors.AsType[*os.PathError](err); ok && pathErr.Op == "read" { // a directory
		verb = pathErr.Op
	}
	if systemErr := svnio.WrapErrno(err, fmt.Sprintf("Can't %s file '%s'", verb, name)); systemErr != nil {
		return nil, systemErr
	}
	return data, err
}

func (cmd *command) checkLogSource(ctx context.Context, lock bool) error {
	label := "log message"
	if lock {
		label = "lock comment"
	}
	if name := cmd.global.messageFile; name != "" && name != "-" {
		if _, err := cmd.client.WorkingInfo(ctx, name); err == nil {
			return svn.NewError(svn.ErrCLLogMessageIsVersionedFile, strings.ToUpper(label[:1])+label[1:]+" file is a versioned file; use '--force-log' to override")
		} else if !errors.Is(err, svn.ErrWCPathNotFound) && !errors.Is(err, svn.ErrWCNotWorkingCopy) {
			return err
		}
	}
	if cmd.global.messageSet {
		if _, err := os.Stat(cmd.global.message); err == nil {
			return svn.NewError(svn.ErrCLLogMessageIsPathname, "The "+label+" is a pathname (was -F intended?); use '--force-log' to override")
		}
	}
	return nil
}

// The dependency-free converters support UTF-8, ASCII and ISO-8859-1.
func (cmd *command) convertText(value string, toEditor bool) (string, error) {
	encoding := cmd.global.encoding
	limit := maxASCIIRune
	switch strings.ToUpper(strings.ReplaceAll(encoding, "-", "")) {
	case "", "UTF8":
		if utf8.ValidString(value) {
			return value, nil
		}
		return "", svn.NewError(svn.ErrBadPropertyValue, "Invalid UTF-8 sequence")
	case "ASCII", "USASCII":
	case "ISO88591", "LATIN1":
		if !toEditor {
			var b strings.Builder
			for i := 0; i < len(value); i++ {
				b.WriteRune(rune(value[i]))
			}
			return b.String(), nil
		}
		limit = maxLatin1Rune
	default:
		return "", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Can't convert string from '%s' to 'UTF-8'", encoding))
	}
	var b strings.Builder
	for _, r := range value {
		if r > limit {
			return "", svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("Can't convert string using '%s'", encoding))
		}
		b.WriteByte(byte(r)) //nolint:gosec // r is at most limit, which fits a byte
	}
	return b.String(), nil
}

func (cmd *command) normalizedText(value, label string) (string, error) {
	value, err := cmd.convertText(value, false)
	if err != nil {
		return "", err
	}
	var normalized strings.Builder
	if err := props.Translate(strings.NewReader(value), &normalized, "LF", nil, false, false); err != nil {
		return "", svn.Wrap(svn.ErrIOInconsistentEol, "Error normalizing "+label+" to internal format", err)
	}
	return normalized.String(), nil
}

func (cmd *command) checkPropertyEncoding(name string) error {
	if cmd.global.encoding != "" && !strings.HasPrefix(name, "svn:") {
		return svn.NewError(svn.ErrUnsupportedFeature, "--encoding option applies only to textual Subversion-controlled properties")
	}
	return nil
}
