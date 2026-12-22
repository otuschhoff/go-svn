package svn

import "fmt"

// NodeKind describes the type of node at a path.
type NodeKind uint8

// NodeNone denotes an absent node; NodeUnknown denotes an undetermined kind.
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

// ParseNodeKind parses a lowercase node kind such as "file" or "dir".
func ParseNodeKind(value string) (NodeKind, error) {
	for _, kind := range []NodeKind{NodeNone, NodeFile, NodeDir, NodeUnknown, NodeSymlink} {
		if value == kind.String() {
			return kind, nil
		}
	}
	return NodeUnknown, fmt.Errorf("unknown node kind %q", value)
}

// Depth controls how far an operation descends into a directory tree.
type Depth int8

// DepthEmpty selects just the target; DepthInfinity includes all descendants.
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

// ParseDepth parses a lowercase depth name such as "files" or "infinity".
func ParseDepth(value string) (Depth, error) {
	for _, depth := range []Depth{DepthUnknown, DepthExclude, DepthEmpty, DepthFiles, DepthImmediates, DepthInfinity} {
		if value == depth.String() {
			return depth, nil
		}
	}
	return DepthUnknown, fmt.Errorf("unknown depth %q", value)
}

// Tristate represents a boolean whose value may be unknown.
type Tristate uint8

// The zero value indicates that neither true nor false was reported.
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
