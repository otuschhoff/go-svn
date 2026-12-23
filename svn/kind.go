package svn

import "fmt"

// NodeKind is the type of a versioned node.
type NodeKind uint8

// Node kinds, numbered as in svn_node_kind_t. NodeNone means that the node does not exist.
const (
	NodeNone NodeKind = iota
	NodeFile
	NodeDir
	NodeUnknown
	NodeSymlink
)

func (kind NodeKind) String() string {
	switch kind {
	case NodeNone:
		return "none"
	case NodeFile:
		return "file"
	case NodeDir:
		return "dir"
	case NodeUnknown:
		return "unknown"
	case NodeSymlink:
		return "symlink"
	default:
		return fmt.Sprintf("NodeKind(%d)", kind)
	}
}

// ParseNodeKind converts the output of NodeKind.String back into a NodeKind.
func ParseNodeKind(value string) (NodeKind, error) {
	for _, kind := range []NodeKind{NodeNone, NodeFile, NodeDir, NodeUnknown, NodeSymlink} {
		if value == kind.String() {
			return kind, nil
		}
	}
	return NodeUnknown, fmt.Errorf("unknown node kind %q", value)
}

// Depth limits how far an operation descends into a directory.
type Depth int8

// Depths, numbered as in svn_depth_t. DepthFiles covers file children only, DepthImmediates
// adds empty child directories, and DepthInfinity covers the whole subtree.
const (
	DepthUnknown    Depth = -2
	DepthExclude    Depth = -1
	DepthEmpty      Depth = 0
	DepthFiles      Depth = 1
	DepthImmediates Depth = 2
	DepthInfinity   Depth = 3
)

func (depth Depth) String() string {
	switch depth {
	case DepthUnknown:
		return "unknown"
	case DepthExclude:
		return "exclude"
	case DepthEmpty:
		return "empty"
	case DepthFiles:
		return "files"
	case DepthImmediates:
		return "immediates"
	case DepthInfinity:
		return "infinity"
	default:
		return fmt.Sprintf("Depth(%d)", depth)
	}
}

// ParseDepth converts the output of Depth.String back into a Depth.
func ParseDepth(value string) (Depth, error) {
	for _, depth := range []Depth{DepthUnknown, DepthExclude, DepthEmpty, DepthFiles, DepthImmediates, DepthInfinity} {
		if value == depth.String() {
			return depth, nil
		}
	}
	return DepthUnknown, fmt.Errorf("unknown depth %q", value)
}

// Tristate is a boolean that may be unknown.
type Tristate uint8

// Tristate values. The zero value is TristateUnknown.
const (
	TristateUnknown Tristate = iota
	TristateFalse
	TristateTrue
)

// String returns the Subversion wire representation ("false", "true", or "unknown").
func (value Tristate) String() string {
	switch value {
	case TristateFalse:
		return "false"
	case TristateTrue:
		return "true"
	case TristateUnknown:
		return "unknown"
	default:
		return "unknown"
	}
}
