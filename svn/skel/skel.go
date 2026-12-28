// Package skel encodes and decodes Subversion skeletons (ported from
// libsvn_subr/skel.c), nested lists of binary atoms used across FSFS,
// WebDAV HTTPv2 POST bodies, and WC-NG metadata.
//
// # Canonical Implicit vs Explicit Atoms
//
// An atom is serialized in implicit form when it is 1..99 bytes long, starts
// with an ASCII letter ('A'..'Z' or 'a'..'z'), and contains neither skel
// whitespace ('\t', '\n', '\f', '\r', ' ') nor parenthesis/bracket delimiters
// ('(', ')', '[', ']'); all other atoms use explicit "<decimal-len> <bytes>"
// framing. [ProplistToProps] decodes zero-length value atoms as non-nil empty
// slices ([]byte{}) so callers can distinguish set empty properties from nil
// property deletions in [svn.Props].
//
// # Defensive Bounds
//
// Inputs and outputs are capped at 64 MiB, list nesting depth at 64 levels
// (which also rejects cyclic [*Node] graphs during [Node.MarshalBinary]), and
// parsed node count at 1,000,000 nodes per skeleton.
package skel

import (
	"bytes"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	maxSize  = 64 << 20
	maxDepth = 64
	// maxNodes bounds total allocated *Node structs so a dense input of tiny
	// atoms/lists cannot amplify memory far beyond maxSize.
	maxNodes = 1_000_000
	// maxImplicitAtomLen matches libsvn_subr/skel.c:unparse (< 100 bytes).
	maxImplicitAtomLen = 100
	decimalBase        = 10
	stackPropKeySlots  = 16
)

// Node is either a byte-string atom or an ordered list of nodes.
// The zero value is an empty atom.
type Node struct {
	Atom     []byte
	Children []*Node
	list     bool
}

// NewAtom makes an atom from a copy of value.
func NewAtom(value []byte) *Node {
	return &Node{Atom: bytes.Clone(value)}
}

// NewString makes an atom from the bytes of value.
func NewString(value string) *Node { return NewAtom([]byte(value)) }

// NewList copies the slice of children but shares the nodes it contains.
func NewList(children ...*Node) *Node {
	return &Node{Children: slices.Clone(children), list: true}
}

// IsAtom reports whether node is a non-nil atom.
func (node *Node) IsAtom() bool { return node != nil && !node.list }

// IsList reports whether node is a non-nil list, including an empty list.
func (node *Node) IsList() bool { return node != nil && node.list }

// IsValidProplist reports whether node is a list of name-value atom pairs.
func IsValidProplist(node *Node) bool {
	if !node.IsList() || len(node.Children)%2 != 0 {
		return false
	}
	for _, child := range node.Children {
		if !child.IsAtom() {
			return false
		}
	}
	return true
}

func isNilSkelStream(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can wrap a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// PropsToProplist copies the properties into a list ordered by name.
func PropsToProplist(properties svn.Props) *Node {
	if len(properties) == 0 {
		return &Node{Children: []*Node{}, list: true}
	}
	var keyStack [stackPropKeySlots]string
	var keys []string
	if len(properties) <= len(keyStack) {
		keys = keyStack[:0]
	} else {
		keys = make([]string, 0, len(properties))
	}
	for key := range properties {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	children := make([]*Node, 0, len(keys)*2)
	for _, key := range keys {
		children = append(children, NewString(key), NewAtom(properties[key]))
	}
	return &Node{Children: children, list: true}
}

// ProplistToProps copies name-value pairs from node, keeping the last value for each name.
// Empty atoms decode as non-nil []byte{} so callers distinguish set empty
// properties from deleted (nil) properties in svn.Props.
func ProplistToProps(node *Node) (svn.Props, error) {
	if !IsValidProplist(node) {
		return nil, malformed("invalid property-list skeleton")
	}
	properties := make(svn.Props, len(node.Children)/2)
	for index := 0; index < len(node.Children); index += 2 {
		raw := node.Children[index+1].Atom
		if len(raw) == 0 {
			properties[string(node.Children[index].Atom)] = []byte{}
		} else {
			properties[string(node.Children[index].Atom)] = bytes.Clone(raw)
		}
	}
	return properties, nil
}

// Parse decodes one skeleton and rejects trailing non-whitespace data.
func Parse(data []byte) (*Node, error) {
	if len(data) == 0 || len(data) > maxSize {
		return nil, malformed("invalid skeleton size %d", len(data))
	}
	parser := parser{data: data}
	node, err := parser.parse(0)
	if err != nil {
		return nil, err
	}
	parser.skipSpace()
	if parser.position != len(data) {
		return nil, malformed("trailing skeleton data at byte %d", parser.position)
	}
	return node, nil
}

// Read reads and parses a single skeleton of at most 64 MiB.
func Read(reader io.Reader) (*Node, error) {
	if isNilSkelStream(reader) {
		return nil, svn.ErrIncorrectParams
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxSize+1))
	if err != nil {
		return nil, svn.Wrap(svn.ErrFSMalformedSkel, "read skeleton", err)
	}
	return Parse(data)
}

// MarshalBinary encodes node using implicit atoms where possible.
func (node *Node) MarshalBinary() ([]byte, error) {
	if node == nil {
		return nil, malformed("nil skeleton")
	}
	var output bytes.Buffer
	if err := node.write(&output, 0); err != nil {
		return nil, err
	}
	if output.Len() > maxSize {
		return nil, malformed("skeleton exceeds %d bytes", maxSize)
	}
	return output.Bytes(), nil
}

// Write writes the binary skeleton to writer after validating the entire tree.
func (node *Node) Write(writer io.Writer) error {
	if isNilSkelStream(writer) {
		return svn.ErrIncorrectParams
	}
	data, err := node.MarshalBinary()
	if err != nil {
		return err
	}
	_, err = writer.Write(data)
	return err
}

func (node *Node) write(output *bytes.Buffer, depth int) error {
	if node == nil {
		return malformed("nil skeleton child")
	}
	if depth > maxDepth {
		return malformed("skeleton nesting exceeds %d", maxDepth)
	}
	if output.Len() > maxSize {
		return malformed("skeleton exceeds %d bytes", maxSize)
	}
	if node.list {
		output.WriteByte('(')
		for index, child := range node.Children {
			if index != 0 {
				output.WriteByte(' ')
			}
			if err := child.write(output, depth+1); err != nil {
				return err
			}
		}
		output.WriteByte(')')
		return nil
	}
	if len(node.Atom) > maxSize || output.Len() > maxSize-len(node.Atom) {
		return malformed("skeleton exceeds %d bytes", maxSize)
	}
	if useImplicit(node.Atom) {
		output.Write(node.Atom)
		return nil
	}
	prefix := strconv.AppendInt(output.AvailableBuffer(), int64(len(node.Atom)), decimalBase)
	prefix = append(prefix, ' ')
	if output.Len()+len(prefix)+len(node.Atom) > maxSize {
		return malformed("skeleton exceeds %d bytes", maxSize)
	}
	output.Write(prefix)
	output.Write(node.Atom)
	return nil
}

type parser struct {
	data     []byte
	position int
	nodes    int
}

func (parser *parser) parse(depth int) (*Node, error) {
	if depth > maxDepth {
		return nil, malformed("skeleton nesting exceeds %d", maxDepth)
	}
	parser.nodes++
	if parser.nodes > maxNodes {
		return nil, malformed("skeleton node count exceeds %d", maxNodes)
	}
	if parser.position >= len(parser.data) {
		return nil, malformed("unexpected end of skeleton")
	}
	current := parser.data[parser.position]
	if current == '(' {
		return parser.parseList(depth)
	}
	if isName(current) {
		return parser.parseImplicit(), nil
	}
	return parser.parseExplicit()
}

func (parser *parser) parseList(depth int) (*Node, error) {
	parser.position++
	children := make([]*Node, 0)
	for {
		parser.skipSpace()
		if parser.position >= len(parser.data) {
			return nil, malformed("unterminated skeleton list")
		}
		if parser.data[parser.position] == ')' {
			parser.position++
			return &Node{Children: children, list: true}, nil
		}
		child, err := parser.parse(depth + 1)
		if err != nil {
			return nil, err
		}
		children = append(children, child)
	}
}

func (parser *parser) parseImplicit() *Node {
	start := parser.position
	parser.position++
	for parser.position < len(parser.data) {
		current := parser.data[parser.position]
		if isSpace(current) || isParen(current) {
			break
		}
		parser.position++
	}
	return NewAtom(parser.data[start:parser.position])
}

func (parser *parser) parseExplicit() (*Node, error) {
	start := parser.position
	var length uint64
	for parser.position < len(parser.data) {
		b := parser.data[parser.position]
		if b < '0' || b > '9' {
			break
		}
		parser.position++
		if length <= maxSize {
			length = length*10 + uint64(b-'0')
		}
	}
	if parser.position == start || parser.position >= len(parser.data) || !isSpace(parser.data[parser.position]) {
		return nil, malformed("invalid explicit atom at byte %d", start)
	}
	if length > maxSize {
		return nil, malformed("invalid atom length at byte %d", start)
	}
	parser.position++
	if len(parser.data)-parser.position < int(length) {
		return nil, malformed("truncated explicit atom at byte %d", start)
	}
	end := parser.position + int(length)
	node := NewAtom(parser.data[parser.position:end])
	parser.position = end
	return node, nil
}

func (parser *parser) skipSpace() {
	for parser.position < len(parser.data) && isSpace(parser.data[parser.position]) {
		parser.position++
	}
}

func useImplicit(atom []byte) bool {
	if len(atom) == 0 || len(atom) >= maxImplicitAtomLen || !isName(atom[0]) {
		return false
	}
	for _, current := range atom[1:] {
		if isSpace(current) || isParen(current) {
			return false
		}
	}
	return true
}

func isName(value byte) bool {
	return value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

func isSpace(value byte) bool {
	return value == '\t' || value == '\n' || value == '\f' || value == '\r' || value == ' '
}

func isParen(value byte) bool {
	return value == '(' || value == ')' || value == '[' || value == ']'
}

func malformed(format string, arguments ...any) error {
	return &svn.Error{Code: svn.ErrFSMalformedSkel, Message: fmt.Sprintf(format, arguments...)}
}
