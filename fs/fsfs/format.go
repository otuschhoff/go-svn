package fsfs

import (
	"bytes"
	"fmt"
	"math"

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
	firstBytes := bytes.TrimSuffix(firstLine, []byte{'\r'})
	// Apache Subversion 1.15.0 libsvn_fs_fs/fs_fs.c:read_format requires
	// unsigned ASCII digits with no leading/trailing spaces or '+' prefix.
	number64, ok := parseNonNegInt64(firstBytes)
	if !ok || number64 < 1 || number64 == 5 || number64 > 8 {
		return Format{}, formatError("unsupported FSFS format %q", firstBytes)
	}
	format := Format{Number: int(number64), Layout: LayoutLinear, Addressing: AddressingPhysical}
	for len(rest) > 0 {
		rawLine, after, _ := bytes.Cut(rest, []byte{'\n'})
		rest = after
		rawLine = bytes.TrimSuffix(rawLine, []byte{'\r'})
		if len(rawLine) == 0 {
			continue
		}
		if err := format.parseOption(rawLine); err != nil {
			return Format{}, err
		}
	}
	// fs_fs.c:573,1385: upgrades preserve physical addressing, even in format 8.
	if format.Addressing == AddressingLogical && format.Layout != LayoutSharded {
		return Format{}, formatError("logical addressing requires a sharded layout")
	}
	return format, nil
}

// parseOption matches Apache Subversion 1.15.0 libsvn_fs_fs/fs_fs.c:read_format:
// options use exact single-ASCII-space prefixes ("layout linear",
// "layout sharded <digits>", "addressing physical", "addressing logical")
// without tabs, leading/trailing spaces, or multi-space runs, with zero heap
// allocations on valid db/format inputs.
func (format *Format) parseOption(line []byte) error {
	switch {
	case string(line) == "layout" || bytes.HasPrefix(line, []byte("layout ")):
		return format.parseLayout(line)
	case string(line) == "addressing" || bytes.HasPrefix(line, []byte("addressing ")):
		if format.Number < 7 {
			return formatError("FSFS format %d does not support addressing options", format.Number)
		}
		arg, ok := bytes.CutPrefix(line, []byte("addressing "))
		if !ok {
			return formatError("invalid addressing %q", line)
		}
		switch string(arg) {
		case string(AddressingPhysical):
			format.Addressing = AddressingPhysical
			return nil
		case string(AddressingLogical):
			format.Addressing = AddressingLogical
			return nil
		default:
			return formatError("invalid addressing %q", line)
		}
	default:
		key, _, _ := bytes.Cut(line, []byte{' '})
		return formatError("unknown FSFS format option %q", key)
	}
}

func (format *Format) parseLayout(line []byte) error {
	if format.Number < 3 {
		return formatError("FSFS format %d does not support layout options", format.Number)
	}
	switch {
	case string(line) == "layout linear":
		format.Layout, format.ShardSize = LayoutLinear, 0
	case bytes.HasPrefix(line, []byte("layout sharded ")):
		// Apache Subversion 1.15.0 libsvn_fs_fs/fs_fs.c:553 parses shard size as
		// unsigned ASCII digits bounded to a positive 32-bit signed int (rejecting
		// '+' prefixes and extra/trailing spaces with E125006).
		rawShard := line[len("layout sharded "):]
		shardSize, ok := parseNonNegInt64(rawShard)
		if !ok || shardSize <= 0 || shardSize > math.MaxInt32 {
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
