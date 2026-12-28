package fsfs

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"fmt"
	"path"
	"strconv"
	"strings"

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
}

func invalidField(code svn.Code, field, value string) error {
	return svn.NewError(code, fmt.Sprintf("%s: invalid %s %q", code, field, value))
}

const maxNodeRevisionLineBytes = 16 << 20

type nodeRevFields struct {
	id           string
	kind         string
	cpath        string
	pred         string
	count        string
	text         string
	props        string
	copyroot     string
	copyfrom     string
	minfoCnt     string
	hasMinfoHere bool
	extra        map[string]string
}

func (f *nodeRevFields) set(nameBytes, valBytes []byte) bool {
	var slot *string
	// Switch on string(nameBytes) directly so Go compares against ASCII literals
	// on the stack without allocating a heap string for every header key.
	switch string(nameBytes) {
	case "id":
		slot = &f.id
	case "type":
		slot = &f.kind
	case "cpath":
		slot = &f.cpath
	case "pred":
		slot = &f.pred
	case "count":
		slot = &f.count
	case "text":
		slot = &f.text
	case "props":
		slot = &f.props
	case "copyroot":
		slot = &f.copyroot
	case "copyfrom":
		slot = &f.copyfrom
	case "minfo-cnt":
		slot = &f.minfoCnt
	case "minfo-here":
		if f.hasMinfoHere && len(valBytes) != 0 {
			return false
		}
		f.hasMinfoHere = true
		return true
	default:
		if f.extra == nil {
			f.extra = make(map[string]string, 2)
		}
		name := string(nameBytes)
		if f.extra[name] != "" {
			return false
		}
		f.extra[name] = string(valBytes)
		return true
	}
	if *slot != "" {
		return false
	}
	*slot = string(valBytes)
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
	if fields.text != "" {
		node.Text, err = readRepresentationField(fields.text, txn != "")
		if err != nil {
			return NodeRevision{}, err
		}
	}
	if fields.props != "" {
		node.Properties, err = readRepresentationField(fields.props, txn != "")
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
	id, err := parseNodeID(fields.id, txn)
	if err != nil {
		return NodeRevision{}, err
	}
	// Ported from subversion/libsvn_fs_fs/low_level.c (1.15.0): svn_fs_fs__read_noderev.
	node := NodeRevision{ID: id, CreatedPath: fields.cpath, CopyFromRev: svn.InvalidRevnum}
	node.CopyRootRev, node.CopyRootPath = id.Revision, node.CreatedPath
	if node.CreatedPath == "" || !canonicalAbsolutePath(node.CreatedPath) {
		return NodeRevision{}, invalidField(svn.ErrFSCorrupt, "created path", node.CreatedPath)
	}
	switch fields.kind {
	case "file":
		node.Kind = svn.NodeFile
	case "dir":
		node.Kind = svn.NodeDir
	default:
		return NodeRevision{}, invalidField(svn.ErrFSCorrupt, "node kind", fields.kind)
	}
	if fields.pred != "" {
		predecessor, parseErr := ParseID(fields.pred)
		if parseErr != nil {
			return NodeRevision{}, parseErr
		}
		node.Predecessor = &predecessor
	}
	if fields.count != "" {
		node.Count, err = strconv.ParseInt(fields.count, 10, 64)
		if err != nil || node.Count < 0 {
			return NodeRevision{}, invalidField(svn.ErrFSCorrupt, "predecessor count", fields.count)
		}
	}
	return node, nil
}

func (node *NodeRevision) readCopyAndMergeinfo(fields *nodeRevFields, mutable bool) error {
	var err error
	if fields.copyroot != "" {
		node.CopyRootRev, node.CopyRootPath, err = readRevisionPath(fields.copyroot, mutable)
		if err != nil {
			return err
		}
	}
	if fields.copyfrom != "" {
		node.CopyFromRev, node.CopyFromPath, err = parseRevisionPath(fields.copyfrom)
		if err != nil {
			return err
		}
	}
	if fields.minfoCnt != "" {
		node.HasMergeinfoCount = true
		node.MergeinfoCount, err = strconv.ParseInt(fields.minfoCnt, 10, 64)
		if err != nil || node.MergeinfoCount < 0 {
			return invalidField(svn.ErrFSCorrupt, "mergeinfo count", fields.minfoCnt)
		}
	}
	node.MergeinfoHere = fields.hasMinfoHere
	return nil
}

func parseRepresentation(value string) (*Representation, error) {
	return readRepresentationField(value, false)
}

func readRepresentationField(value string, mutable bool) (*Representation, error) {
	if mutable && value == "-1" {
		return &Representation{Revision: svn.InvalidRevnum}, nil
	}
	fields, fieldCount := splitRepresentation(value)
	if fieldCount < 5 || fieldCount > 7 {
		return nil, invalidField(svn.ErrFSCorrupt, "representation", value)
	}
	var numbers [4]int64
	for index := range numbers {
		parsed, err := strconv.ParseInt(fields[index], 10, 64)
		if err != nil || !validRepNumber(parsed, index, mutable) {
			return nil, invalidField(svn.ErrFSCorrupt, "representation", value)
		}
		numbers[index] = parsed
	}
	representation := &Representation{Revision: svn.Revnum(numbers[0]), Item: numbers[1], Length: numbers[2], ExpandedSize: numbers[3], MD5: fields[4]}
	if !validHexDigest(representation.MD5, md5.Size) {
		return nil, invalidField(svn.ErrFSCorrupt, "representation MD5", representation.MD5)
	}
	if fieldCount > 5 && fields[5] != "-" {
		representation.SHA1 = fields[5]
		if !validHexDigest(representation.SHA1, sha1.Size) {
			return nil, invalidField(svn.ErrFSCorrupt, "representation SHA1", representation.SHA1)
		}
	}
	if fieldCount > 6 && fields[6] != "-" {
		representation.Uniquifier = fields[6]
	}
	return representation, nil
}

// splitRepresentation avoids allocating a slice and stops at one field more than is valid.
func splitRepresentation(value string) ([8]string, int) {
	var fields [8]string
	count := 0
	for field := range strings.FieldsSeq(value) {
		fields[count] = field
		count++
		if count == len(fields) {
			break
		}
	}
	return fields, count
}

// Only a transaction representation may use -1 in the revision slot.
func validRepNumber(value int64, index int, mutable bool) bool {
	return value >= 0 || (mutable && index == 0 && value == -1)
}

func parseRevisionPath(value string) (svn.Revnum, string, error) {
	return readRevisionPath(value, false)
}

func readRevisionPath(value string, mutable bool) (svn.Revnum, string, error) {
	revisionText, path, ok := strings.Cut(value, " ")
	if !ok {
		return svn.InvalidRevnum, "", invalidField(svn.ErrFSCorrupt, "revision path", value)
	}
	revision, err := strconv.ParseInt(revisionText, 10, 64)
	if err != nil || revision < 0 && (!mutable || revision != -1) || !canonicalAbsolutePath(path) {
		return svn.InvalidRevnum, "", invalidField(svn.ErrFSCorrupt, "revision path", value)
	}
	return svn.Revnum(revision), path, nil
}

func validHexDigest(value string, size int) bool {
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

func canonicalAbsolutePath(value string) bool {
	return strings.HasPrefix(value, "/") && strings.IndexByte(value, 0) < 0 && !strings.Contains(value, "//") && value == path.Clean(value)
}
