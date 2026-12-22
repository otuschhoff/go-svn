package fsfs

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// Layout describes how revisions and their properties are grouped on disk.
type Layout string

// Linear layouts use one directory; sharded layouts group revisions by number.
const (
	LayoutLinear  Layout = "linear"
	LayoutSharded Layout = "sharded"
)

// Addressing selects how FSFS locates items in a revision file.
type Addressing string

// Physical addresses are byte offsets; logical addresses are indexed item numbers.
const (
	AddressingPhysical Addressing = "physical"
	AddressingLogical  Addressing = "logical"
)

// Format describes the FSFS version and options recorded in db/format.
type Format struct {
	Number     int
	Layout     Layout
	ShardSize  int64
	Addressing Addressing
}

func parseFormat(data []byte) (Format, error) {
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	if !scanner.Scan() {
		return Format{}, formatError("missing FSFS format number")
	}
	number, err := strconv.Atoi(strings.TrimSpace(scanner.Text()))
	if err != nil || number < 1 || number == 5 || number > 8 {
		return Format{}, formatError("unsupported FSFS format %q", strings.TrimSpace(scanner.Text()))
	}
	format := Format{Number: number, Layout: LayoutLinear, Addressing: AddressingPhysical}
	for scanner.Scan() {
		if err = format.parseOption(scanner.Text()); err != nil {
			return Format{}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return Format{}, errctx.Wrap("scan FSFS format options", err)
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
		shardSize, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || shardSize <= 0 {
			return formatError("invalid sharded layout %q", line)
		}
		format.Layout, format.ShardSize = LayoutSharded, shardSize
	default:
		return formatError("invalid layout %q", line)
	}
	return nil
}

func formatError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", svn.ErrFSUnsupportedFormat, fmt.Sprintf(format, args...))
}
