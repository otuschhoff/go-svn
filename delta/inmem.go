package delta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

var (
	errTreeEditorClosed      = errors.New("tree editor is closed")
	errTreeTextDeltaClosed   = errors.New("text delta is closed")
	errTreeTextDeltaReclosed = errors.New("text delta is already closed")
)

// TreeNode holds the in-memory state of a file, directory, or absent entry.
type TreeNode struct {
	Kind            svn.NodeKind
	Props           svn.Props
	Content         []byte
	ContentChecksum svn.Checksum
	CopyFrom        *CopySource
	Absent          bool
	Children        map[string]*TreeNode
}

// Clone returns an independent deep copy of node and all of its descendants.
func (node *TreeNode) Clone() *TreeNode {
	if node == nil {
		return nil
	}
	var children map[string]*TreeNode
	if node.Children != nil {
		children = make(map[string]*TreeNode, len(node.Children))
		for name, child := range node.Children {
			children[name] = child.Clone()
		}
	}
	return &TreeNode{
		Kind:    node.Kind,
		Props:   node.Props.Clone(),
		Content: bytes.Clone(node.Content),
		ContentChecksum: svn.Checksum{
			Kind:   node.ContentChecksum.Kind,
			Digest: bytes.Clone(node.ContentChecksum.Digest),
		},
		CopyFrom: cloneCopySource(node.CopyFrom),
		Absent:   node.Absent,
		Children: children,
	}
}

// TreeBuilder applies editor operations directly to an in-memory tree.
type TreeBuilder struct {
	root           *TreeNode
	TargetRevision svn.Revnum
	closed         bool
	aborted        bool
}

// NewTreeBuilder starts an edit with an empty root directory.
func NewTreeBuilder() *TreeBuilder {
	return &TreeBuilder{root: newDirectoryNode()}
}

// NewTreeBuilderFrom continues editing an existing tree and takes ownership of root.
// Call [TreeNode.Clone] first when preserving an immutable snapshot of a prior tree.
func NewTreeBuilderFrom(root *TreeNode) *TreeBuilder {
	if root == nil {
		root = newDirectoryNode()
	} else if root.Kind == svn.NodeNone {
		root.Kind = svn.NodeDir
	}
	return &TreeBuilder{root: root}
}

// Root returns the live tree, including changes made during an edit.
func (builder *TreeBuilder) Root() *TreeNode {
	if builder == nil {
		return nil
	}
	return builder.root
}

func (builder *TreeBuilder) checkOpen() error {
	if builder == nil || builder.root == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil tree builder")
	}
	if builder.closed || builder.aborted {
		return errTreeEditorClosed
	}
	return nil
}

// SetTargetRevision records the revision the edit is building.
func (builder *TreeBuilder) SetTargetRevision(_ context.Context, revision svn.Revnum) error {
	if err := builder.checkOpen(); err != nil {
		return err
	}
	builder.TargetRevision = revision
	return nil
}

// OpenRoot opens the current tree for editing unless the edit has ended.
func (builder *TreeBuilder) OpenRoot(context.Context, svn.Revnum) (DirEditor, error) {
	if err := builder.checkOpen(); err != nil {
		return nil, err
	}
	if builder.root.Kind != svn.NodeDir {
		return nil, svn.NewError(svn.ErrFSNotDirectory, "tree builder root is not a directory")
	}
	return &treeDir{owner: builder, node: builder.root}, nil
}

// CloseEdit marks the edit complete and prevents further mutations.
func (builder *TreeBuilder) CloseEdit(context.Context) error {
	if err := builder.checkOpen(); err != nil {
		return err
	}
	builder.closed = true
	return nil
}

// AbortEdit stops the edit without rolling back changes already made.
func (builder *TreeBuilder) AbortEdit(context.Context) error {
	if builder == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil tree builder")
	}
	builder.aborted = true
	return nil
}

type (
	treeDir struct {
		owner  *TreeBuilder
		node   *TreeNode
		closed bool
	}
	treeFile struct {
		owner  *TreeBuilder
		node   *TreeNode
		source []byte
		target []byte
		closed bool
	}
)

type treeWindows struct {
	file   *treeFile
	closed bool
}

func newDirectoryNode() *TreeNode {
	return &TreeNode{Kind: svn.NodeDir, Props: make(svn.Props), Children: make(map[string]*TreeNode)}
}

func ensureChildren(node *TreeNode) map[string]*TreeNode {
	if node.Children == nil {
		node.Children = make(map[string]*TreeNode)
	}
	return node.Children
}

func validTreeEntryName(path string) (string, error) {
	if strings.IndexByte(path, 0) >= 0 {
		return "", svn.NewError(svn.ErrFSPathSyntax, fmt.Sprintf("invalid entry path %q", path))
	}
	canon := svnpath.RelpathCanonicalize(path)
	for part := range strings.SplitSeq(canon, "/") {
		if part == ".." {
			return "", svn.NewError(svn.ErrFSPathSyntax, fmt.Sprintf("invalid entry path %q", path))
		}
	}
	name := svnpath.RelpathBasename(canon)
	if name == "" {
		return "", svn.NewError(svn.ErrFSPathSyntax, fmt.Sprintf("empty entry name in %q", path))
	}
	return name, nil
}

func (directory *treeDir) checkWritable() error {
	if directory == nil || directory.node == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil tree directory editor")
	}
	if directory.closed || (directory.owner != nil && (directory.owner.closed || directory.owner.aborted)) {
		return errTreeEditorClosed
	}
	return nil
}

func (directory *treeDir) DeleteEntry(_ context.Context, path string, _ svn.Revnum) error {
	if err := directory.checkWritable(); err != nil {
		return err
	}
	name, err := validTreeEntryName(path)
	if err != nil {
		return err
	}
	if _, ok := directory.node.Children[name]; !ok {
		return svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("delete missing entry %q", path))
	}
	delete(directory.node.Children, name)
	return nil
}

func (directory *treeDir) AddDirectory(_ context.Context, path string, source *CopySource) (DirEditor, error) {
	if err := directory.checkWritable(); err != nil {
		return nil, err
	}
	name, err := validTreeEntryName(path)
	if err != nil {
		return nil, err
	}
	children := ensureChildren(directory.node)
	if _, exists := children[name]; exists {
		return nil, svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("entry %q already exists", path))
	}
	node := newDirectoryNode()
	node.CopyFrom = cloneCopySource(source)
	children[name] = node
	return &treeDir{owner: directory.owner, node: node}, nil
}

func (directory *treeDir) OpenDirectory(_ context.Context, path string, _ svn.Revnum) (DirEditor, error) {
	if err := directory.checkWritable(); err != nil {
		return nil, err
	}
	node, err := directory.child(path, svn.NodeDir)
	if err != nil {
		return nil, err
	}
	return &treeDir{owner: directory.owner, node: node}, nil
}

func (directory *treeDir) ChangeProp(_ context.Context, name string, value []byte) error {
	if err := directory.checkWritable(); err != nil {
		return err
	}
	changeNodeProp(directory.node, name, value)
	return nil
}

func (directory *treeDir) AbsentDirectory(_ context.Context, path string) error {
	if err := directory.checkWritable(); err != nil {
		return err
	}
	name, err := validTreeEntryName(path)
	if err != nil {
		return err
	}
	ensureChildren(directory.node)[name] = &TreeNode{Kind: svn.NodeDir, Absent: true, Props: make(svn.Props), Children: make(map[string]*TreeNode)}
	return nil
}

func (directory *treeDir) AddFile(_ context.Context, path string, source *CopySource) (FileEditor, error) {
	if err := directory.checkWritable(); err != nil {
		return nil, err
	}
	name, err := validTreeEntryName(path)
	if err != nil {
		return nil, err
	}
	children := ensureChildren(directory.node)
	if _, exists := children[name]; exists {
		return nil, svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("entry %q already exists", path))
	}
	node := &TreeNode{Kind: svn.NodeFile, Props: make(svn.Props), ContentChecksum: svn.EmptyMD5, CopyFrom: cloneCopySource(source)}
	children[name] = node
	return &treeFile{owner: directory.owner, node: node}, nil
}

func (directory *treeDir) OpenFile(_ context.Context, path string, _ svn.Revnum) (FileEditor, error) {
	if err := directory.checkWritable(); err != nil {
		return nil, err
	}
	node, err := directory.child(path, svn.NodeFile)
	if err != nil {
		return nil, err
	}
	return &treeFile{owner: directory.owner, node: node}, nil
}

func (directory *treeDir) AbsentFile(_ context.Context, path string) error {
	if err := directory.checkWritable(); err != nil {
		return err
	}
	name, err := validTreeEntryName(path)
	if err != nil {
		return err
	}
	ensureChildren(directory.node)[name] = &TreeNode{Kind: svn.NodeFile, Absent: true, Props: make(svn.Props), ContentChecksum: svn.EmptyMD5}
	return nil
}

func (directory *treeDir) Close(context.Context) error {
	if err := directory.checkWritable(); err != nil {
		return err
	}
	directory.closed = true
	return nil
}

func (directory *treeDir) child(path string, kind svn.NodeKind) (*TreeNode, error) {
	name, err := validTreeEntryName(path)
	if err != nil {
		return nil, err
	}
	node, ok := directory.node.Children[name]
	if !ok || node == nil || node.Absent {
		return nil, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("entry %q is not a %s", path, kind))
	}
	if node.Kind != kind {
		code := svn.ErrFSNotFile
		if kind == svn.NodeDir {
			code = svn.ErrFSNotDirectory
		}
		return nil, svn.NewError(code, fmt.Sprintf("entry %q is not a %s", path, kind))
	}
	return node, nil
}

// SetCopyBase seeds a copied file when the driver can supply its pristine
// bytes and properties. The subsequent edit is relative to this source.
func (file *treeFile) SetCopyBase(contents []byte, props svn.Props) {
	if file == nil || file.node == nil {
		return
	}
	cloned := bytes.Clone(contents)
	file.node.Content = cloned
	file.node.ContentChecksum = svn.Sum(svn.ChecksumMD5, cloned)
	file.node.Props = props.Clone()
}

func (file *treeFile) checkWritable() error {
	if file == nil || file.node == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil tree file editor")
	}
	if file.closed || (file.owner != nil && (file.owner.closed || file.owner.aborted)) {
		return errTreeEditorClosed
	}
	return nil
}

func (file *treeFile) ApplyTextDelta(_ context.Context, base *svn.Checksum) (WindowHandler, error) {
	if err := file.checkWritable(); err != nil {
		return nil, err
	}
	if base != nil {
		if !supportedChecksumKind(base.Kind) {
			return nil, svn.NewError(svn.ErrBadChecksumKind, base.Kind.String())
		}
		actual := svn.Sum(base.Kind, file.node.Content)
		if !actual.Equal(*base) {
			return nil, svn.NewError(svn.ErrChecksumMismatch, "base checksum")
		}
	}
	file.source = bytes.Clone(file.node.Content)
	file.target = nil
	return &treeWindows{file: file}, nil
}

func (file *treeFile) ChangeProp(_ context.Context, name string, value []byte) error {
	if err := file.checkWritable(); err != nil {
		return err
	}
	changeNodeProp(file.node, name, value)
	return nil
}

func (file *treeFile) Close(_ context.Context, result *svn.Checksum) error {
	if err := file.checkWritable(); err != nil {
		return err
	}
	if result != nil {
		if !supportedChecksumKind(result.Kind) {
			return svn.NewError(svn.ErrBadChecksumKind, result.Kind.String())
		}
		actual := svn.Sum(result.Kind, file.node.Content)
		if !actual.Equal(*result) {
			return svn.NewError(svn.ErrChecksumMismatch, "result checksum")
		}
	}
	file.closed = true
	return nil
}

func (windows *treeWindows) Window(window *Window) error {
	if windows == nil || windows.file == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil tree window handler")
	}
	if window == nil {
		return windows.Close()
	}
	if windows.closed {
		return errTreeTextDeltaClosed
	}
	if err := windows.file.checkWritable(); err != nil {
		return err
	}
	if window.SourceOffset < 0 || window.SourceLength < 0 || window.TargetLength < 0 {
		return invalidOps("negative window offset or length")
	}
	if window.SourceOffset > int64(len(windows.file.source)) || int64(window.SourceLength) > int64(len(windows.file.source))-window.SourceOffset {
		return invalidOps("source view exceeds file contents")
	}
	start := int(window.SourceOffset)
	// Grow target directly and apply into its spare capacity to avoid allocating
	// a separate window slice and copying it a second time.
	prevLen := len(windows.file.target)
	target := slices.Grow(windows.file.target, window.TargetLength)
	applied, err := ApplyWindowInto(target[prevLen:prevLen], windows.file.source[start:start+window.SourceLength], *window)
	if err != nil {
		return err
	}
	windows.file.target = target[:prevLen+len(applied)]
	return nil
}

func (windows *treeWindows) Close() error {
	if windows == nil || windows.file == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil tree window handler")
	}
	if windows.closed {
		return errTreeTextDeltaReclosed
	}
	if err := windows.file.checkWritable(); err != nil {
		return err
	}
	windows.closed = true
	windows.file.node.Content = windows.file.target
	windows.file.node.ContentChecksum = svn.Sum(svn.ChecksumMD5, windows.file.node.Content)
	return nil
}

func changeNodeProp(node *TreeNode, name string, value []byte) {
	if value == nil {
		delete(node.Props, name)
		return
	}
	if node.Props == nil {
		node.Props = make(svn.Props)
	}
	node.Props[name] = bytes.Clone(value)
}

func cloneCopySource(source *CopySource) *CopySource {
	if source == nil {
		return nil
	}
	return new(*source)
}

func supportedChecksumKind(kind svn.ChecksumKind) bool {
	return kind == svn.ChecksumMD5 || kind == svn.ChecksumSHA1 || kind == svn.ChecksumFNV1a32
}
