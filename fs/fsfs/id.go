package fsfs

import (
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
	if !ok || !validIDTokenString(node) {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", value)
	}
	copyID, revPart, ok := strings.Cut(rest, ".")
	if !ok || !validIDTokenString(copyID) || strings.IndexByte(revPart, '.') >= 0 || !strings.HasPrefix(revPart, "r") {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", value)
	}
	revText, itemText, ok := strings.Cut(revPart[1:], "/")
	if !ok || strings.IndexByte(itemText, '/') >= 0 {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision location", value)
	}
	revision, ok := parseNonNegInt64String(revText)
	if !ok {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision revision", value)
	}
	item, ok := parseNonNegInt64String(itemText)
	if !ok {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision item", value)
	}
	return ID{Node: internCommonIDToken(node), Copy: internCommonIDToken(copyID), Revision: svn.Revnum(revision), Item: item}, nil
}

func parseIDBytes(value []byte) (ID, error) {
	dot1 := indexByte(value, '.')
	if dot1 <= 0 || !validIDTokenBytes(value[:dot1]) {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", string(value))
	}
	rest := value[dot1+1:]
	dot2 := indexByte(rest, '.')
	if dot2 <= 0 || !validIDTokenBytes(rest[:dot2]) {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", string(value))
	}
	revPart := rest[dot2+1:]
	if len(revPart) < 4 || revPart[0] != 'r' || indexByte(revPart, '.') >= 0 {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision ID", string(value))
	}
	slash := indexByte(revPart[1:], '/')
	if slash <= 0 {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision location", string(value))
	}
	revBytes := revPart[1 : 1+slash]
	itemBytes := revPart[2+slash:]
	if indexByte(itemBytes, '/') >= 0 {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision location", string(value))
	}
	revision, ok := parseNonNegInt64Bytes(revBytes)
	if !ok {
		return ID{}, invalidField(svn.ErrFSGeneral, "node-revision revision", string(value))
	}
	item, ok := parseNonNegInt64Bytes(itemBytes)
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

func indexByte(b []byte, target byte) int {
	for i, c := range b {
		if c == target {
			return i
		}
	}
	return -1
}

func validIDTokenString(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		if s[i] <= ' ' || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func validIDTokenBytes(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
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

func parseNonNegInt64String(s string) (int64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	const maxDiv10 = (1<<63 - 1) / 10
	var n uint64
	for i := range len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		digit := uint64(c - '0')
		if n > maxDiv10 && (n > maxDiv10+1 || digit > 7) {
			return 0, false
		}
		if n*10+digit > 1<<63-1 {
			return 0, false
		}
		n = n*10 + digit
	}
	return int64(n), true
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
