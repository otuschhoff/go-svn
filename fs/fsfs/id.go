package fsfs

import (
	"bytes"
	"math"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

const idFormatBufBytes = 64

// ID identifies a node revision by its lineage, copy and location in FSFS.
type ID struct {
	Node     string
	Copy     string
	Revision svn.Revnum
	Item     int64
}

// ParseID decodes a committed FSFS node-revision ID of the form node.copy.rREV/ITEM.
func ParseID(value string) (ID, error) {
	node, rest, ok := strings.Cut(value, ".")
	if !ok || !validVisibleASCIIToken(node) {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", value)
	}
	copyID, revPart, ok := strings.Cut(rest, ".")
	if !ok || !validVisibleASCIIToken(copyID) || strings.IndexByte(revPart, '.') >= 0 || !strings.HasPrefix(revPart, "r") {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", value)
	}
	revText, itemText, ok := strings.Cut(revPart[1:], "/")
	if !ok || strings.IndexByte(itemText, '/') >= 0 {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision location", value)
	}
	revision, ok := parseNonNegInt64(revText)
	if !ok {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision revision", value)
	}
	item, ok := parseNonNegInt64(itemText)
	if !ok {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision item", value)
	}
	return ID{Node: internCommonIDToken(node), Copy: internCommonIDToken(copyID), Revision: svn.Revnum(revision), Item: item}, nil
}

func parseIDBytes(value []byte) (ID, error) {
	dot1 := bytes.IndexByte(value, '.')
	if dot1 <= 0 || !validIDTokenBytes(value[:dot1]) {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", string(value))
	}
	rest := value[dot1+1:]
	dot2 := bytes.IndexByte(rest, '.')
	if dot2 <= 0 || !validIDTokenBytes(rest[:dot2]) {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", string(value))
	}
	revPart := rest[dot2+1:]
	if len(revPart) < 4 || revPart[0] != 'r' || bytes.IndexByte(revPart, '.') >= 0 {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", string(value))
	}
	slash := bytes.IndexByte(revPart[1:], '/')
	if slash <= 0 {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision location", string(value))
	}
	revBytes := revPart[1 : 1+slash]
	itemBytes := revPart[2+slash:]
	if bytes.IndexByte(itemBytes, '/') >= 0 {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision location", string(value))
	}
	revision, ok := parseNonNegInt64(revBytes)
	if !ok {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision revision", string(value))
	}
	item, ok := parseNonNegInt64(itemBytes)
	if !ok {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision item", string(value))
	}
	return ID{
		Node:     internCommonIDBytes(value[:dot1]),
		Copy:     internCommonIDBytes(rest[:dot2]),
		Revision: svn.Revnum(revision),
		Item:     item,
	}, nil
}

func validIDTokenBytes(b []byte) bool {
	return validVisibleASCIIToken(b)
}

func internCommonIDToken(s string) string {
	if s == "0" {
		return "0"
	}
	return s
}

func internCommonIDBytes(b []byte) string {
	if string(b) == "0" {
		return "0"
	}
	return string(b)
}

func parseNonNegInt64[S ~string | ~[]byte](field S) (int64, bool) {
	if len(field) == 0 {
		return 0, false
	}
	var n uint64
	for i := range len(field) {
		b := field[i]
		if b < '0' || b > '9' {
			return 0, false
		}
		digit := uint64(b - '0')
		if n > (uint64(math.MaxInt64)-digit)/10 {
			return 0, false
		}
		n = n*10 + digit
	}
	return int64(n), true
}

func parseNonNegInt64String(s string) (int64, bool) {
	return parseNonNegInt64(s)
}

func (id ID) String() string {
	var stack [idFormatBufBytes]byte
	buf := append(stack[:0], id.Node...)
	buf = append(buf, '.')
	buf = append(buf, id.Copy...)
	buf = append(buf, '.', 'r')
	buf = strconv.AppendInt(buf, int64(id.Revision), 10)
	buf = append(buf, '/')
	buf = strconv.AppendInt(buf, id.Item, 10)
	return string(buf)
}
