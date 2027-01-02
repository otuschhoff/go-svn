package fsfs

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"fmt"

	"github.com/otuschhoff/go-svn/svn"
)

// Representation describes the location, sizes and checksums of stored node data.
type Representation struct {
	Revision     svn.Revnum
	Item         int64
	Length       int64
	ExpandedSize int64
	MD5          string
	SHA1         string
	Uniquifier   string
	// placeholder distinguishes the bare mutable "-1" marker from a full
	// 5-7 field mutable representation whose MD5 is an all-zero wildcard.
	placeholder bool
}

// NodeRevision records a file or directory version and its ancestry in FSFS.
type NodeRevision struct {
	ID                ID
	Kind              svn.NodeKind
	Predecessor       *ID
	Count             int64
	Text              *Representation
	Properties        *Representation
	CreatedPath       string
	CopyRootPath      string
	CopyRootRev       svn.Revnum
	CopyFromPath      string
	CopyFromRev       svn.Revnum
	MergeinfoCount    int64
	MergeinfoHere     bool
	HasMergeinfoCount bool
	IsFreshTxnRoot    bool
}

func invalidField(code svn.Code, field, value string) error {
	return svn.NewError(code, fmt.Sprintf("%s: invalid %s %q", code, field, value))
}

const (
	maxNodeRevisionLineBytes = 16 << 20
	maxUnknownNodeRevHeaders = 64
)

const (
	nrSeenID uint16 = 1 << iota
	nrSeenKind
	nrSeenCPath
	nrSeenPred
	nrSeenCount
	nrSeenText
	nrSeenProps
	nrSeenCopyroot
	nrSeenCopyfrom
	nrSeenMinfoCnt
	nrSeenMinfoHere
	nrSeenFreshTxnRoot
)

type nodeRevFields struct {
	id        []byte
	kind      []byte
	cpath     []byte
	pred      []byte
	count     []byte
	text      []byte
	props     []byte
	copyroot  []byte
	copyfrom  []byte
	minfoCnt  []byte
	seenMask  uint16
	seenExtra map[string]struct{}
}

func (f *nodeRevFields) markSeen(flag uint16) bool {
	if f.seenMask&flag != 0 {
		return false
	}
	f.seenMask |= flag
	return true
}

func (f *nodeRevFields) set(nameBytes, valBytes []byte) bool {
	if len(nameBytes) == 0 {
		return false
	}
	// Switch on string(nameBytes) directly so Go compares against ASCII literals
	// on the stack without allocating a heap string for every header key.
	switch string(nameBytes) {
	case "id":
		f.id = valBytes
		return f.markSeen(nrSeenID)
	case "type":
		f.kind = valBytes
		return f.markSeen(nrSeenKind)
	case "cpath":
		f.cpath = valBytes
		return f.markSeen(nrSeenCPath)
	case "pred":
		f.pred = valBytes
		return f.markSeen(nrSeenPred)
	case "count":
		f.count = valBytes
		return f.markSeen(nrSeenCount)
	case "text":
		f.text = valBytes
		return f.markSeen(nrSeenText)
	case "props":
		f.props = valBytes
		return f.markSeen(nrSeenProps)
	case "copyroot":
		f.copyroot = valBytes
		return f.markSeen(nrSeenCopyroot)
	case "copyfrom":
		f.copyfrom = valBytes
		return f.markSeen(nrSeenCopyfrom)
	case "minfo-cnt":
		f.minfoCnt = valBytes
		return f.markSeen(nrSeenMinfoCnt)
	case "minfo-here":
		return f.markSeen(nrSeenMinfoHere)
	case "is-fresh-txn-root":
		return f.markSeen(nrSeenFreshTxnRoot)
	default:
		return f.recordExtraHeader(nameBytes)
	}
}

func (f *nodeRevFields) recordExtraHeader(nameBytes []byte) bool {
	if len(f.seenExtra) >= maxUnknownNodeRevHeaders {
		return false
	}
	if f.seenExtra == nil {
		f.seenExtra = make(map[string]struct{}, 2)
	}
	if _, exists := f.seenExtra[string(nameBytes)]; exists {
		return false
	}
	f.seenExtra[string(nameBytes)] = struct{}{}
	return true
}

func (f *nodeRevFields) parse(data []byte) error {
	terminated := false
	for rest := data; len(rest) > 0; {
		rawLine, after, hasNL := bytes.Cut(rest, []byte{'\n'})
		rest = after
		if len(rawLine) >= maxNodeRevisionLineBytes {
			return svn.Wrap(svn.ErrFSCorrupt, "node-revision line exceeds limit", bufio.ErrTooLong)
		}
		if !hasNL {
			return svn.NewError(svn.ErrFSCorrupt, "truncated node-revision header")
		}
		if bytes.IndexByte(rawLine, 0) >= 0 {
			return svn.NewError(svn.ErrFSCorrupt, "node-revision header contains NUL")
		}
		rawLine = bytes.TrimSuffix(rawLine, []byte{'\r'})
		if len(rawLine) == 0 {
			terminated = true
			break
		}
		nameBytes, valBytes, ok := bytes.Cut(rawLine, []byte(": "))
		if !ok || !f.set(nameBytes, valBytes) {
			return invalidField(svn.ErrFSCorrupt, "node-revision field", string(rawLine))
		}
	}
	if !terminated {
		return svn.NewError(svn.ErrFSCorrupt, "missing node-revision header terminator")
	}
	return nil
}

func parseNodeRevision(data []byte) (NodeRevision, error) {
	return readNodeRevision(data, "")
}

func readNodeRevision(data []byte, txn string) (NodeRevision, error) {
	var fields nodeRevFields
	if err := fields.parse(data); err != nil {
		return NodeRevision{}, err
	}
	node, err := parseNodeHeader(&fields, txn)
	if err != nil {
		return NodeRevision{}, err
	}
	if fields.seenMask&nrSeenText != 0 {
		node.Text, err = readRepresentationBytes(fields.text, txn != "")
		if err != nil {
			return NodeRevision{}, err
		}
	}
	if fields.seenMask&nrSeenProps != 0 {
		node.Properties, err = readRepresentationBytes(fields.props, txn != "")
		if err != nil {
			return NodeRevision{}, err
		}
	}
	if err = node.readCopyAndMergeinfo(&fields, txn != ""); err != nil {
		return NodeRevision{}, err
	}
	return node, nil
}

func parseNodeHeader(fields *nodeRevFields, txn string) (NodeRevision, error) {
	var (
		id  ID
		err error
	)
	if txn == "" {
		id, err = parseDiskIDBytes(fields.id)
	} else {
		id, err = parseNodeID(string(fields.id), txn)
		if err != nil {
			return NodeRevision{}, invalidField(svn.ErrFSCorrupt, "node-revision ID", string(fields.id))
		}
	}
	if err != nil {
		return NodeRevision{}, err
	}
	// Ported from subversion/libsvn_fs_fs/low_level.c (1.15.0): svn_fs_fs__read_noderev.
	cpath := internCommonPathBytes(fields.cpath)
	node := NodeRevision{ID: id, CreatedPath: cpath, CopyFromRev: svn.InvalidRevnum}
	node.CopyRootRev, node.CopyRootPath = id.Revision, node.CreatedPath
	if node.CreatedPath == "" || !canonicalAbsolutePath(node.CreatedPath) {
		return NodeRevision{}, invalidField(svn.ErrFSCorrupt, "created path", node.CreatedPath)
	}
	switch string(fields.kind) {
	case "file":
		node.Kind = svn.NodeFile
	case "dir":
		node.Kind = svn.NodeDir
	default:
		return NodeRevision{}, invalidField(svn.ErrFSCorrupt, "node kind", string(fields.kind))
	}
	if fields.seenMask&nrSeenPred != 0 {
		predecessor, parseErr := parseDiskIDBytes(fields.pred)
		if parseErr != nil {
			return NodeRevision{}, parseErr
		}
		if txn == "" && predecessor.Revision >= id.Revision {
			return NodeRevision{}, invalidField(svn.ErrFSCorrupt, "predecessor revision", string(fields.pred))
		}
		node.Predecessor = &predecessor
	}
	if fields.seenMask&nrSeenCount != 0 {
		var ok bool
		node.Count, ok = parseNonNegInt64(fields.count)
		if !ok {
			return NodeRevision{}, invalidField(svn.ErrFSCorrupt, "predecessor count", string(fields.count))
		}
	}
	return node, nil
}

func (node *NodeRevision) readCopyAndMergeinfo(fields *nodeRevFields, mutable bool) error {
	var err error
	if fields.seenMask&nrSeenCopyroot != 0 {
		node.CopyRootRev, node.CopyRootPath, err = readRevisionPathBytes(fields.copyroot, mutable, node.CreatedPath)
		if err != nil {
			return err
		}
		if !mutable && (!node.CopyRootRev.IsValid() || node.CopyRootRev > node.ID.Revision) {
			return invalidField(svn.ErrFSCorrupt, "copyroot revision", string(fields.copyroot))
		}
	}
	if fields.seenMask&nrSeenCopyfrom != 0 {
		node.CopyFromRev, node.CopyFromPath, err = readRevisionPathBytes(fields.copyfrom, false, "")
		if err != nil {
			return err
		}
		if !mutable && (!node.CopyFromRev.IsValid() || node.CopyFromRev >= node.ID.Revision) {
			return invalidField(svn.ErrFSCorrupt, "copy source", string(fields.copyfrom))
		}
	}
	if fields.seenMask&nrSeenMinfoCnt != 0 {
		var ok bool
		node.HasMergeinfoCount = true
		node.MergeinfoCount, ok = parseNonNegInt64(fields.minfoCnt)
		if !ok {
			return invalidField(svn.ErrFSCorrupt, "mergeinfo count", string(fields.minfoCnt))
		}
	}
	node.MergeinfoHere = fields.seenMask&nrSeenMinfoHere != 0
	node.IsFreshTxnRoot = fields.seenMask&nrSeenFreshTxnRoot != 0
	return nil
}

func readRepresentationBytes(value []byte, mutable bool) (*Representation, error) {
	if mutable && string(value) == "-1" {
		return &Representation{Revision: svn.InvalidRevnum, placeholder: true}, nil
	}
	fields, fieldCount := splitRepresentationBytes(value)
	if fieldCount < 5 || fieldCount > 7 {
		return nil, invalidField(svn.ErrFSCorrupt, "representation", string(value))
	}
	var numbers [4]int64
	for index := range numbers {
		parsed, ok := parseRepNumberBytes(fields[index], index, mutable)
		if !ok {
			return nil, invalidField(svn.ErrFSCorrupt, "representation", string(value))
		}
		numbers[index] = parsed
	}
	if !validHexDigest(fields[4], md5.Size) {
		return nil, invalidField(svn.ErrFSCorrupt, "representation MD5", string(fields[4]))
	}
	representation := &Representation{
		Revision:     svn.Revnum(numbers[0]),
		Item:         numbers[1],
		Length:       numbers[2],
		ExpandedSize: numbers[3],
	}
	// Apache Subversion 1.15.0 libsvn_subr/checksum.c:218-246 treats an
	// all-zero hex digest as NULL (unknown/wildcard checksum) and parses hex
	// into binary bytes formatted as canonical lowercase hex; normalizing both
	// all-zero digests to "" and uppercase 'A'..'F' to lowercase prevents
	// case-sensitive Cache repKey and rep-cache.db lookups from missing.
	if !isAllZeroHexBytes(fields[4]) {
		representation.MD5 = canonicalLowerHexBytes(fields[4])
	}
	if fieldCount > 5 && string(fields[5]) != "-" {
		if !validHexDigest(fields[5], sha1.Size) {
			return nil, invalidField(svn.ErrFSCorrupt, "representation SHA1", string(fields[5]))
		}
		if !isAllZeroHexBytes(fields[5]) {
			representation.SHA1 = canonicalLowerHexBytes(fields[5])
		}
	}
	if fieldCount > 6 && string(fields[6]) != "-" {
		if !validVisibleASCIIToken(fields[6]) {
			return nil, invalidField(svn.ErrFSCorrupt, "representation uniquifier", string(fields[6]))
		}
		representation.Uniquifier = string(fields[6])
	}
	return representation, nil
}

// splitRepresentationBytes avoids allocating a slice and stops at one field more than is valid.
func splitRepresentationBytes(value []byte) ([8][]byte, int) {
	var fields [8][]byte
	count := 0
	for rest := value; count < len(fields); {
		field, tail := nextASCIIField(rest)
		if len(field) == 0 {
			break
		}
		fields[count] = field
		count++
		rest = tail
	}
	return fields, count
}

// Only a transaction representation may use -1 in the revision slot.
func parseRepNumberBytes(field []byte, index int, mutable bool) (int64, bool) {
	if mutable && index == 0 && string(field) == "-1" {
		return -1, true
	}
	return parseNonNegInt64(field)
}

func readRevisionPathBytes(value []byte, mutable bool, reusePath string) (svn.Revnum, string, error) {
	revBytes, pathBytes, ok := bytes.Cut(value, []byte{' '})
	if !ok {
		return svn.InvalidRevnum, "", invalidField(svn.ErrFSCorrupt, "revision path", string(value))
	}
	revision, revOK := parseRepNumberBytes(revBytes, 0, mutable)
	if !revOK {
		return svn.InvalidRevnum, "", invalidField(svn.ErrFSCorrupt, "revision path", string(value))
	}
	var p string
	if reusePath != "" && string(pathBytes) == reusePath {
		p = reusePath
	} else {
		p = internCommonPathBytes(pathBytes)
	}
	if !canonicalAbsolutePath(p) {
		return svn.InvalidRevnum, "", invalidField(svn.ErrFSCorrupt, "revision path", string(value))
	}
	return svn.Revnum(revision), p, nil
}

func internCommonPathBytes(b []byte) string {
	if string(b) == "/" {
		return "/"
	}
	return string(b)
}

func validHexDigest[S ~string | ~[]byte](value S, size int) bool {
	if len(value) != size*2 {
		return false
	}
	for i := range len(value) {
		b := value[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') && (b < 'A' || b > 'F') {
			return false
		}
	}
	return true
}

func isAllZeroHexBytes(value []byte) bool {
	if len(value) == 0 {
		return false
	}
	for _, b := range value {
		if b != '0' {
			return false
		}
	}
	return true
}

func canonicalLowerHexBytes(b []byte) string {
	for i, c := range b {
		if c >= 'A' && c <= 'F' {
			var lower [sha1.Size * 2]byte
			copy(lower[:], b)
			for j := i; j < len(b); j++ {
				if lower[j] >= 'A' && lower[j] <= 'F' {
					lower[j] += 'a' - 'A'
				}
			}
			return string(lower[:len(b)])
		}
	}
	return string(b)
}

func hasKnownDigest(hexDigest string) bool {
	return hexDigest != "" && !isAllZeroDigest(hexDigest)
}

func canonicalAbsolutePath(value string) bool {
	if value == "" || value[0] != '/' {
		return false
	}
	if value == "/" {
		return true
	}
	segStart := 1
	for i := 1; i <= len(value); i++ {
		if i < len(value) && value[i] == 0 {
			return false
		}
		if i == len(value) || value[i] == '/' {
			seg := value[segStart:i]
			if seg == "" || seg == "." || seg == ".." {
				return false
			}
			segStart = i + 1
		}
	}
	return true
}
