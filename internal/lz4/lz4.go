// Package lz4 encodes and decodes raw LZ4 blocks for svndiff2.
package lz4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

var (
	errTruncatedMatchOffset = errors.New("truncated match offset")
	errMatchExceedsBounds   = errors.New("match exceeds output bounds")
)

const (
	maxOffset = 65535
	hashBits  = 16
)

var matchTables = sync.Pool{New: func() any { return new([1 << hashBits]int) }} //nolint:gochecknoglobals // reuse the large per-block hash table across concurrent encoders

const (
	lastLiterals   = 5
	matchFindLimit = 12
)

// DecodeBlock decodes one raw LZ4 block and requires exactly size output bytes.
func DecodeBlock(source []byte, size int) ([]byte, error) {
	if size < 0 {
		return nil, fmt.Errorf("negative output size")
	}
	output := make([]byte, 0, size)
	position := 0
	for position < len(source) {
		token := source[position]
		position++
		literalLength, err := readLength(source, &position, int(token>>4))
		if err != nil {
			return nil, err
		}
		if literalLength > size-len(output) || literalLength > len(source)-position {
			return nil, fmt.Errorf("literal exceeds block bounds")
		}
		output = append(output, source[position:position+literalLength]...)
		position += literalLength
		if position == len(source) {
			break
		}
		output, err = appendMatch(output, source, &position, token)
		if err != nil {
			return nil, err
		}
	}
	if position != len(source) || len(output) != size {
		return nil, fmt.Errorf("decoded %d bytes, want %d", len(output), size)
	}
	return output, nil
}

// The capacity is the declared block size. Matches may overlap their own output.
func appendMatch(output, source []byte, position *int, token byte) ([]byte, error) {
	if len(source)-*position < 2 {
		return nil, errTruncatedMatchOffset
	}
	offset := int(binary.LittleEndian.Uint16(source[*position:]))
	*position += 2
	if offset == 0 || offset > len(output) {
		return nil, fmt.Errorf("invalid match offset %d", offset)
	}
	matchLength, err := readLength(source, position, int(token&0x0f))
	if err != nil {
		return nil, err
	}
	matchLength += 4
	if matchLength > cap(output)-len(output) {
		return nil, errMatchExceedsBounds
	}
	start := len(output) - offset
	for index := 0; index < matchLength; index++ {
		output = append(output, output[start+index])
	}
	return output, nil
}

// EncodeBlock encodes one independent raw LZ4 block using greedy matches.
func EncodeBlock(source []byte) []byte {
	if len(source) == 0 {
		return []byte{0}
	}
	if len(source) < matchFindLimit {
		return appendLastLiterals(nil, source)
	}
	table, ok := matchTables.Get().(*[1 << hashBits]int)
	if !ok {
		table = new([1 << hashBits]int)
	}
	defer matchTables.Put(table)
	for index := range table {
		table[index] = -1
	}
	output := make([]byte, 0, min(len(source), 512))
	anchor := 0
	position := 0
	for position+matchFindLimit <= len(source) {
		sequence := binary.LittleEndian.Uint32(source[position:])
		hash := int((sequence * 2654435761) >> (32 - hashBits))
		candidate := table[hash]
		table[hash] = position
		if candidate < 0 || position-candidate > maxOffset || !equal4(source[candidate:], source[position:]) {
			position++
			continue
		}
		matchLength := 4
		for position+matchLength < len(source)-lastLiterals && source[candidate+matchLength] == source[position+matchLength] {
			matchLength++
		}
		output = appendSequence(output, source[anchor:position], position-candidate, matchLength)
		position += matchLength
		anchor = position
		if position+matchFindLimit <= len(source) {
			previous := position - 2
			sequence = binary.LittleEndian.Uint32(source[previous:])
			table[int((sequence*2654435761)>>(32-hashBits))] = previous
		}
	}
	return appendLastLiterals(output, source[anchor:])
}

func readLength(source []byte, position *int, length int) (int, error) {
	if length != 15 {
		return length, nil
	}
	for {
		if *position >= len(source) {
			return 0, fmt.Errorf("truncated extended length")
		}
		value := int(source[*position])
		*position++
		if length > int(^uint(0)>>1)-value {
			return 0, fmt.Errorf("length overflow")
		}
		length += value
		if value != 255 {
			return length, nil
		}
	}
}

func appendSequence(output, literals []byte, offset, matchLength int) []byte {
	literalNibble := min(len(literals), 15)
	matchNibble := min(matchLength-4, 15)
	output = append(output, byte(literalNibble)<<4|byte(matchNibble&0x0f))
	output = appendExtendedLength(output, len(literals)-15)
	output = append(output, literals...)
	output = binary.LittleEndian.AppendUint16(output, uint16(offset&maxOffset))
	return appendExtendedLength(output, matchLength-4-15)
}

func appendLastLiterals(output, literals []byte) []byte {
	token := len(literals)
	if token > 15 {
		token = 15
	}
	output = append(output, byte(token<<4))
	output = appendExtendedLength(output, len(literals)-15)
	return append(output, literals...)
}

func appendExtendedLength(output []byte, extra int) []byte {
	for ; extra >= 0; extra -= 255 {
		if extra < 255 {
			return append(output, byte(extra))
		}
		output = append(output, 255)
	}
	return output
}

func equal4(first, second []byte) bool {
	return binary.LittleEndian.Uint32(first) == binary.LittleEndian.Uint32(second)
}
