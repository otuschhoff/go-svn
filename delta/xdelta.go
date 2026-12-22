package delta

import "bytes"

const (
	xdeltaBlockSize     = 64
	xdeltaMaxCandidates = 64
	xdeltaGoodMatch     = 1024
)

func buildSourceIndex(source []byte) map[uint32][]int {
	index := make(map[uint32][]int)
	if len(source) < xdeltaBlockSize {
		return index
	}
	hash := rollingHash(source[:xdeltaBlockSize])
	index[hash] = append(index[hash], 0)
	for position := 1; position+xdeltaBlockSize <= len(source); position++ {
		hash = rollHash(hash, source[position-1], source[position+xdeltaBlockSize-1])
		index[hash] = append(index[hash], position)
	}
	return index
}

func buildWindow(source, target []byte, sourceOffset int64) Window {
	window := Window{SourceOffset: sourceOffset, SourceLength: len(source), TargetLength: len(target)}
	// libsvn_delta/text_delta.c:156 and xdelta.c:383-395. Imports and
	// unchanged windows need neither a match table nor a rolling scan.
	if len(source) == 0 {
		appendLiteral(&window, target)
		return window
	}
	if len(target) > 0 && bytes.HasPrefix(source, target) {
		window.Ops = []Op{{Kind: OpSource, Length: len(target)}}
		return window
	}
	// xdelta.c:383-401: a prefix or trailer saves space above four bytes.
	position := 0
	for position < min(len(source), len(target)) && source[position] == target[position] {
		position++
	}
	if position > 4 {
		window.Ops = append(window.Ops, Op{Kind: OpSource, Length: position})
	} else {
		position = 0
	}
	literalStart := appendSourceMatches(&window, source, target, position)
	// store_delta_trailer only examines the pending insert.
	end := 0
	for end < min(len(source), len(target)-literalStart) && source[len(source)-1-end] == target[len(target)-1-end] {
		end++
	}
	if end <= 4 {
		end = 0
	}
	appendLiteral(&window, target[literalStart:len(target)-end])
	if end != 0 {
		window.Ops = append(window.Ops, Op{Kind: OpSource, Offset: len(source) - end, Length: end})
	}
	return window
}

func appendSourceMatches(window *Window, source, target []byte, position int) int {
	if len(source) < xdeltaBlockSize || len(target)-position < xdeltaBlockSize {
		return position
	}
	literalStart := position
	index := buildSourceIndex(source)
	for position+xdeltaBlockSize <= len(target) {
		block := target[position : position+xdeltaBlockSize]
		matchOffset, matchLength := findSourceMatch(source, target[position:], index[rollingHash(block)])
		if matchLength == 0 {
			position++
			continue
		}
		appendLiteral(window, target[literalStart:position])
		window.Ops = append(window.Ops, Op{Kind: OpSource, Offset: matchOffset, Length: matchLength})
		position += matchLength
		literalStart = position
	}
	return literalStart
}

func findSourceMatch(source, target []byte, candidates []int) (int, int) {
	matchOffset, matchLength := -1, 0
	for _, candidate := range candidates[:min(len(candidates), xdeltaMaxCandidates)] {
		if !bytes.Equal(source[candidate:candidate+xdeltaBlockSize], target[:xdeltaBlockSize]) {
			continue
		}
		length := xdeltaBlockSize
		for candidate+length < len(source) && length < len(target) && source[candidate+length] == target[length] {
			length++
		}
		if length >= xdeltaGoodMatch {
			return candidate, length
		}
		if length > matchLength {
			matchOffset, matchLength = candidate, length
		}
	}
	return matchOffset, matchLength
}

func appendLiteral(window *Window, literal []byte) {
	if len(literal) == 0 {
		return
	}
	offset := len(window.NewData)
	window.NewData = append(window.NewData, literal...)
	window.Ops = append(window.Ops, Op{Kind: OpNew, Offset: offset, Length: len(literal)})
}

func rollingHash(block []byte) uint32 {
	var low, high uint32
	for _, value := range block {
		low += uint32(value)
		high += low
	}
	return low | high<<16
}

func rollHash(hash uint32, outgoing, incoming byte) uint32 {
	low := hash&0xffff - uint32(outgoing) + uint32(incoming)
	high := hash>>16 - uint32(xdeltaBlockSize)*uint32(outgoing) + low
	return low&0xffff | high<<16
}
