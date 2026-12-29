package delta

import (
	"bytes"
	"math"
	"sync"
)

const (
	xdeltaBlockSize      = 64
	xdeltaMaxCandidates  = 64
	xdeltaMaxBucketChain = xdeltaMaxCandidates * 4
	xdeltaGoodMatch      = 1024
	xdeltaHashBits       = 16
	xdeltaHashShift      = 32 - xdeltaHashBits
	xdeltaHashBuckets    = 1 << xdeltaHashBits
	xdeltaHashMultiplier = 2654435761
	xdeltaMinCopyLen     = 4
	xdeltaRollHalfBits   = 16
	xdeltaRollHalfMask   = 0xffff
)

// xdeltaIndex stores rolling-hash candidate chains in flat arrays so 100 KiB
// source windows index with zero map or slice allocations. A generation stamp
// avoids clearing the 64K bucket table between windows.
type xdeltaIndex struct {
	gen   uint32
	stamp [xdeltaHashBuckets]uint32
	head  [xdeltaHashBuckets]int32
	tail  [xdeltaHashBuckets]int32
	chain [xdeltaHashBuckets]uint16
	next  []int32
	hash  []uint32
}

//nolint:gochecknoglobals // process-wide sync.Pool reusing flat xdelta source indexes across windows
var xdeltaIndexPool = sync.Pool{
	New: func() any {
		return &xdeltaIndex{
			next: make([]int32, MaxWindowSize),
			hash: make([]uint32, MaxWindowSize),
		}
	},
}

func acquireSourceIndex(source []byte) *xdeltaIndex {
	idx, ok := xdeltaIndexPool.Get().(*xdeltaIndex)
	if !ok || idx == nil {
		idx = &xdeltaIndex{
			next: make([]int32, max(len(source), MaxWindowSize)),
			hash: make([]uint32, max(len(source), MaxWindowSize)),
		}
	} else if len(idx.next) < len(source) {
		idx.next = make([]int32, len(source))
		idx.hash = make([]uint32, len(source))
	}
	idx.gen++
	if idx.gen == 0 {
		clear(idx.stamp[:])
		idx.gen = 1
	}
	if len(source) < xdeltaBlockSize {
		return idx
	}
	hash := rollingHash(source[:xdeltaBlockSize])
	idx.insert(hash, 0)
	for position := 1; position+xdeltaBlockSize <= len(source); position++ {
		hash = rollHash(hash, source[position-1], source[position+xdeltaBlockSize-1])
		idx.insert(hash, position)
	}
	return idx
}

func releaseSourceIndex(idx *xdeltaIndex) {
	if idx == nil || len(idx.next) != MaxWindowSize {
		return
	}
	xdeltaIndexPool.Put(idx)
}

func (idx *xdeltaIndex) insert(hash uint32, position int) {
	bucket := (hash * xdeltaHashMultiplier) >> xdeltaHashShift
	pos := int32(position) //nolint:gosec // window positions are bounded by len(source)
	idx.hash[position] = hash
	idx.next[position] = -1
	if idx.stamp[bucket] != idx.gen {
		idx.stamp[bucket] = idx.gen
		idx.head[bucket] = pos
		idx.tail[bucket] = pos
		idx.chain[bucket] = 1
		return
	}
	if idx.chain[bucket] >= xdeltaMaxBucketChain {
		return
	}
	idx.next[idx.tail[bucket]] = pos
	idx.tail[bucket] = pos
	idx.chain[bucket]++
}

func buildWindow(source, target []byte, sourceOffset int64) Window {
	window := Window{SourceOffset: sourceOffset, SourceLength: len(source), TargetLength: len(target)}
	if len(target) == 0 {
		return window
	}
	// libsvn_delta/text_delta.c:156 and xdelta.c:383-395. Imports and
	// unchanged windows need neither a match table nor a rolling scan.
	if len(source) == 0 {
		appendLiteral(&window, target)
		return window
	}
	if bytes.HasPrefix(source, target) {
		window.Ops = []Op{{Kind: OpSource, Length: len(target)}}
		return window
	}
	// xdelta.c:383-401: a prefix or trailer saves space above four bytes.
	position := 0
	for position < min(len(source), len(target)) && source[position] == target[position] {
		position++
	}
	if position > xdeltaMinCopyLen {
		appendSourceOp(&window, 0, position)
	} else {
		position = 0
	}
	literalStart := appendSourceMatches(&window, source, target, position)
	// store_delta_trailer only examines the pending insert.
	end := 0
	for end < min(len(source), len(target)-literalStart) && source[len(source)-1-end] == target[len(target)-1-end] {
		end++
	}
	if end <= xdeltaMinCopyLen {
		end = 0
	}
	appendLiteral(&window, target[literalStart:len(target)-end])
	if end != 0 {
		appendSourceOp(&window, len(source)-end, end)
	}
	return window
}

func appendSourceMatches(window *Window, source, target []byte, position int) int {
	indexedSource := source[:min(len(source), math.MaxInt32)]
	if len(indexedSource) < xdeltaBlockSize || len(target)-position < xdeltaBlockSize {
		return position
	}
	literalStart := position
	index := acquireSourceIndex(indexedSource)
	defer releaseSourceIndex(index)
	// Maintain the rolling hash in O(1) across non-matching byte steps and
	// only recompute from scratch after jumping past a matched span.
	hash := rollingHash(target[position : position+xdeltaBlockSize])
	for position+xdeltaBlockSize <= len(target) {
		matchOffset, matchLength := index.findMatch(source, target[position:], hash)
		if matchLength == 0 {
			position++
			if position+xdeltaBlockSize <= len(target) {
				hash = rollHash(hash, target[position-1], target[position+xdeltaBlockSize-1])
			}
			continue
		}
		// Apache Subversion 1.15.0 subversion/libsvn_delta/xdelta.c:309-315:
		// extend a matched block backwards into any pending literal bytes
		// (e.g. when earlier positions hit a full hash-bucket chain).
		for matchOffset > 0 && position > literalStart && source[matchOffset-1] == target[position-1] {
			matchOffset--
			position--
			matchLength++
		}
		appendLiteral(window, target[literalStart:position])
		appendSourceOp(window, matchOffset, matchLength)
		position += matchLength
		literalStart = position
		if position+xdeltaBlockSize <= len(target) {
			hash = rollingHash(target[position : position+xdeltaBlockSize])
		}
	}
	return literalStart
}

func (idx *xdeltaIndex) findMatch(source, target []byte, hash uint32) (int, int) {
	bucket := (hash * xdeltaHashMultiplier) >> xdeltaHashShift
	if idx.stamp[bucket] != idx.gen {
		return -1, 0
	}
	matchOffset, matchLength := -1, 0
	checked := 0
	for cand := idx.head[bucket]; cand >= 0 && checked < xdeltaMaxCandidates; cand = idx.next[cand] {
		candidate := int(cand)
		if idx.hash[candidate] != hash {
			continue
		}
		checked++
		if !bytes.Equal(source[candidate:candidate+xdeltaBlockSize], target[:xdeltaBlockSize]) {
			continue
		}
		length := extendMatch(source[candidate:], target)
		if length >= xdeltaGoodMatch {
			return candidate, length
		}
		if length > matchLength {
			matchOffset, matchLength = candidate, length
		}
	}
	return matchOffset, matchLength
}

func extendMatch(source, target []byte) int {
	limit := min(len(source), len(target))
	length := xdeltaBlockSize
	for length < limit && source[length] == target[length] {
		length++
	}
	return length
}

// appendSourceOp appends an OpSource, coalescing contiguous source copies to
// match Apache Subversion 1.15.0 subversion/libsvn_delta/text_delta.c:214-228.
func appendSourceOp(window *Window, offset, length int) {
	if length <= 0 {
		return
	}
	if n := len(window.Ops); n > 0 {
		last := &window.Ops[n-1]
		if last.Kind == OpSource && last.Offset+last.Length == offset {
			last.Length += length
			return
		}
	}
	window.Ops = append(window.Ops, Op{Kind: OpSource, Offset: offset, Length: length})
}

func appendLiteral(window *Window, literal []byte) {
	if len(literal) == 0 {
		return
	}
	offset := len(window.NewData)
	window.NewData = append(window.NewData, literal...)
	if n := len(window.Ops); n > 0 {
		last := &window.Ops[n-1]
		if last.Kind == OpNew && last.Offset+last.Length == offset {
			last.Length += len(literal)
			return
		}
	}
	window.Ops = append(window.Ops, Op{Kind: OpNew, Offset: offset, Length: len(literal)})
}

func rollingHash(block []byte) uint32 {
	var low, high uint32
	for _, value := range block {
		low += uint32(value)
		high += low
	}
	return low | high<<xdeltaRollHalfBits
}

func rollHash(hash uint32, outgoing, incoming byte) uint32 {
	low := hash&xdeltaRollHalfMask - uint32(outgoing) + uint32(incoming)
	high := hash>>xdeltaRollHalfBits - uint32(xdeltaBlockSize)*uint32(outgoing) + low
	return low&xdeltaRollHalfMask | high<<xdeltaRollHalfBits
}
