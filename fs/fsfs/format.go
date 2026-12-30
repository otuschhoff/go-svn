package fsfs

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

// Layout describes how revisions and their properties are grouped on disk.
type Layout string

// Linear layouts use one directory; sharded layouts group revisions by number.
const (
	LayoutLinear  Layout = "linear"
	LayoutSharded Layout = "sharded"
)

// Valid reports whether l is a recognized FSFS on-disk revision layout
// ("linear" or "sharded").
func (l Layout) Valid() bool {
	return l == LayoutLinear || l == LayoutSharded
}

// String returns the db/format token for l.
func (l Layout) String() string { return string(l) }

// Addressing selects how FSFS locates items in a revision file.
type Addressing string

// Physical addresses are byte offsets; logical addresses are indexed item numbers.
const (
	AddressingPhysical Addressing = "physical"
	AddressingLogical  Addressing = "logical"
)

// Valid reports whether a is a recognized FSFS item-addressing mode
// ("physical" or "logical").
func (a Addressing) Valid() bool {
	return a == AddressingPhysical || a == AddressingLogical
}

// String returns the db/format token for a.
func (a Addressing) String() string { return string(a) }

// Format describes the FSFS version and options recorded in db/format.
type Format struct {
	Number     int
	Layout     Layout
	ShardSize  int64
	Addressing Addressing
}

func parseFormat(data []byte) (Format, error) {
	if len(data) == 0 {
		return Format{}, formatError("missing FSFS format number")
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return Format{}, formatError("FSFS format contains NUL byte")
	}
	firstLine, rest, _ := bytes.Cut(data, []byte{'\n'})
	firstText := string(bytes.TrimSpace(firstLine))
	// Apache Subversion 1.15.0 libsvn_fs_fs/fs_fs.c:read_format requires
	// unsigned ASCII digits (rejecting '+' prefixes with E125006).
	if !isASCIIDigits(firstText) {
		return Format{}, formatError("unsupported FSFS format %q", firstText)
	}
	number, err := strconv.Atoi(firstText)
	if err != nil || number < 1 || number == 5 || number > 8 {
		return Format{}, formatError("unsupported FSFS format %q", firstText)
	}
	format := Format{Number: number, Layout: LayoutLinear, Addressing: AddressingPhysical}
	for len(rest) > 0 {
		rawLine, after, _ := bytes.Cut(rest, []byte{'\n'})
		rest = after
		rawLine = bytes.TrimSuffix(rawLine, []byte{'\r'})
		if len(bytes.TrimSpace(rawLine)) == 0 {
			continue
		}
		if err = format.parseOption(string(rawLine)); err != nil {
			return Format{}, err
		}
	}
	// fs_fs.c:573,1385: upgrades preserve physical addressing, even in format 8.
	if format.Addressing == AddressingLogical && format.Layout != LayoutSharded {
		return Format{}, formatError("logical addressing requires a sharded layout")
	}
	return format, nil
}

func (format *Format) parseOption(line string) error {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return nil
	}
	switch fields[0] {
	case "layout":
		return format.parseLayout(line, fields)
	case "addressing":
		if format.Number < 7 {
			return formatError("FSFS format %d does not support addressing options", format.Number)
		}
		if len(fields) != 2 || fields[1] != string(AddressingPhysical) && fields[1] != string(AddressingLogical) {
			return formatError("invalid addressing %q", line)
		}
		format.Addressing = Addressing(fields[1])
		return nil
	default:
		return formatError("unknown FSFS format option %q", fields[0])
	}
}

func (format *Format) parseLayout(line string, fields []string) error {
	if format.Number < 3 {
		return formatError("FSFS format %d does not support layout options", format.Number)
	}
	switch {
	case len(fields) == 2 && fields[1] == string(LayoutLinear):
		format.Layout, format.ShardSize = LayoutLinear, 0
	case len(fields) == 3 && fields[1] == string(LayoutSharded):
		// Apache Subversion 1.15.0 libsvn_fs_fs/fs_fs.c:553 parses shard size as
		// unsigned ASCII digits bounded to a positive 32-bit signed int (rejecting
		// '+' prefixes with E125006).
		if !isASCIIDigits(fields[2]) {
			return formatError("invalid sharded layout %q", line)
		}
		shardSize, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || shardSize <= 0 || shardSize > math.MaxInt32 {
			return formatError("invalid sharded layout %q", line)
		}
		format.Layout, format.ShardSize = LayoutSharded, shardSize
	default:
		return formatError("invalid layout %q", line)
	}
	return nil
}

func formatError(format string, args ...any) error {
	return svn.NewError(svn.ErrFSUnsupportedFormat, fmt.Sprintf(format, args...))
}
