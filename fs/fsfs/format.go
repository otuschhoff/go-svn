package fsfs

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

type Layout string

const (
	LayoutLinear  Layout = "linear"
	LayoutSharded Layout = "sharded"
)

type Addressing string

const (
	AddressingPhysical Addressing = "physical"
	AddressingLogical  Addressing = "logical"
)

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
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "layout":
			if number < 3 {
				return Format{}, formatError("FSFS format %d does not support layout options", number)
			}
			switch {
			case len(fields) == 2 && fields[1] == string(LayoutLinear):
				format.Layout = LayoutLinear
				format.ShardSize = 0
			case len(fields) == 3 && fields[1] == string(LayoutSharded):
				shardSize, parseErr := strconv.ParseInt(fields[2], 10, 64)
				if parseErr != nil || shardSize <= 0 {
					return Format{}, formatError("invalid sharded layout %q", scanner.Text())
				}
				format.Layout, format.ShardSize = LayoutSharded, shardSize
			default:
				return Format{}, formatError("invalid layout %q", scanner.Text())
			}
		case "addressing":
			if number < 7 {
				return Format{}, formatError("FSFS format %d does not support addressing options", number)
			}
			if len(fields) != 2 || fields[1] != string(AddressingPhysical) && fields[1] != string(AddressingLogical) {
				return Format{}, formatError("invalid addressing %q", scanner.Text())
			}
			format.Addressing = Addressing(fields[1])
		default:
			return Format{}, formatError("unknown FSFS format option %q", fields[0])
		}
	}
	if err := scanner.Err(); err != nil {
		return Format{}, err
	}
	// fs_fs.c:573,1385: upgrades preserve physical addressing, even in format 8.
	if format.Addressing == AddressingLogical && format.Layout != LayoutSharded {
		return Format{}, formatError("logical addressing requires a sharded layout")
	}
	return format, nil
}

func formatError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", svn.ErrFSUnsupportedFormat, fmt.Sprintf(format, args...))
}
