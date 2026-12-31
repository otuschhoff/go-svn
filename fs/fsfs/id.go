package fsfs

import (
	"math"
	"strconv"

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
	return parseIDWithCode(value, svn.ErrFSGeneral)
}

func parseIDBytes(value []byte) (ID, error) {
	return parseIDWithCode(value, svn.ErrFSGeneral)
}

// parseDiskIDBytes decodes an on-disk FSFS node-revision ID, classifying
// malformed headers as svn.ErrFSCorrupt (matching libsvn_fs_fs/low_level.c).
func parseDiskIDBytes(value []byte) (ID, error) {
	return parseIDWithCode(value, svn.ErrFSCorrupt)
}

func indexByteSeq[S ~string | ~[]byte](s S, c byte) int {
	for i := range len(s) {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func internIDComponent[S ~string | ~[]byte](s S) string {
	if len(s) == 1 && s[0] == '0' {
		return "0"
	}
	return string(s)
}

func parseIDWithCode[S ~string | ~[]byte](value S, errCode svn.Code) (ID, error) {
	dot1 := indexByteSeq(value, '.')
	if dot1 <= 0 || !validVisibleASCIIToken(value[:dot1]) {
		return ID{}, invalidField(errCode, "node-revision ID", string(value))
	}
	rest := value[dot1+1:]
	dot2 := indexByteSeq(rest, '.')
	if dot2 <= 0 || !validVisibleASCIIToken(rest[:dot2]) {
		return ID{}, invalidField(errCode, "node-revision ID", string(value))
	}
	revPart := rest[dot2+1:]
	if len(revPart) < 4 || revPart[0] != 'r' || indexByteSeq(revPart, '.') >= 0 {
		return ID{}, invalidField(errCode, "node-revision ID", string(value))
	}
	slash := indexByteSeq(revPart[1:], '/')
	if slash <= 0 {
		return ID{}, invalidField(errCode, "node-revision location", string(value))
	}
	revSeq := revPart[1 : 1+slash]
	itemSeq := revPart[2+slash:]
	if indexByteSeq(itemSeq, '/') >= 0 {
		return ID{}, invalidField(errCode, "node-revision location", string(value))
	}
	revision, ok := parseNonNegInt64(revSeq)
	if !ok {
		return ID{}, invalidField(errCode, "node-revision revision", string(value))
	}
	item, ok := parseNonNegInt64(itemSeq)
	if !ok {
		return ID{}, invalidField(errCode, "node-revision item", string(value))
	}
	return ID{
		Node:     internIDComponent(value[:dot1]),
		Copy:     internIDComponent(rest[:dot2]),
		Revision: svn.Revnum(revision),
		Item:     item,
	}, nil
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
