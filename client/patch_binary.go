package client

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

type binaryBlock struct {
	delta bool
	data  []byte
}

var errPatchBinary = errors.New("invalid Git binary patch")

// Bound both decompression and Git delta expansion before allocating output.
const maxPatchBinary = 256 << 20

const (
	// maxCompressedPatchBytes caps base85-decoded compressed payload bytes
	// before zlib inflation (incompressible data grows by at most ~0.1% + framing).
	maxCompressedPatchBytes = maxPatchBinary + maxPatchBinary/10 + 64
	gitDeltaCopyFlag        = 0x80
	gitDeltaDefaultCopySize = 1 << 16
)

func readBinaryBlock(lines []string) (binaryBlock, int, error) {
	var block binaryBlock
	if len(lines) == 0 {
		return block, 0, errPatchBinary
	}
	kind, size, _ := strings.Cut(noEOL(lines[0]), " ")
	n, err := strconv.Atoi(size)
	block.delta = kind == "delta"
	if err != nil || n < 0 || n > maxPatchBinary || (!block.delta && kind != "literal") {
		return block, 0, errPatchBinary
	}
	var compressed []byte
	i := 1
	for ; i < len(lines); i++ {
		s := noEOL(lines[i])
		// svn diff may start the next file immediately after the reverse block.
		if s == "" || strings.HasPrefix(s, "Index: ") || strings.HasPrefix(s, "diff --git ") || strings.HasPrefix(s, "Property changes on: ") {
			break
		}
		compressed, err = appendBase85(compressed, s)
		if err != nil {
			return block, 0, err
		}
	}
	r, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return block, 0, fmt.Errorf("decompress binary patch: %w", err)
	}
	defer func() { _ = r.Close() }()
	block.data, err = io.ReadAll(io.LimitReader(r, int64(n)+1))
	if err != nil || len(block.data) != n {
		return block, 0, errPatchBinary
	}
	return block, i, nil
}

// appendBase85 decodes one line: its length and groups of five digits.
func appendBase85(dst []byte, line string) ([]byte, error) {
	count := strings.IndexByte(lengths, line[0])
	if count < 1 || len(line) != 1+base85WordChars*((count+base85WordBytes-1)/base85WordBytes) {
		return nil, errPatchBinary
	}
	end := len(dst) + count
	if end > maxCompressedPatchBytes {
		return nil, errPatchBinary
	}
	for j := 1; j < len(line); j += base85WordChars {
		var v uint64
		for k := range base85WordChars {
			digit := strings.IndexByte(alphabet, line[j+k])
			if digit < 0 {
				return nil, errPatchBinary
			}
			v = v*base85Radix + uint64(digit)
		}
		if v > math.MaxUint32 {
			return nil, errPatchBinary
		}
		dst = binary.BigEndian.AppendUint32(dst, uint32(v))
	}
	return dst[:end], nil
}

func (b binaryBlock) apply(src string) (string, error) {
	if !b.delta {
		return string(b.data), nil
	}
	r := bytes.NewReader(b.data)
	base, err := binary.ReadUvarint(r)
	if err != nil || base != uint64(len(src)) {
		return "", errPatchBinary
	}
	size, err := binary.ReadUvarint(r)
	if err != nil || size > maxPatchBinary {
		return "", errPatchBinary
	}
	var out strings.Builder
	targetSize := int(size)
	out.Grow(targetSize)
	for r.Len() > 0 {
		op, _ := r.ReadByte()
		var chunk string
		if op < gitDeltaCopyFlag {
			chunk, err = b.insert(r, int(op))
		} else {
			chunk, err = copyChunk(r, op, src)
		}
		if err != nil {
			return "", err
		}
		out.WriteString(chunk)
		if out.Len() > targetSize {
			return "", errPatchBinary
		}
	}
	if out.Len() != targetSize {
		return "", errPatchBinary
	}
	return out.String(), nil
}

// insert reads n literal bytes of the delta. Zero is reserved.
func (b binaryBlock) insert(r *bytes.Reader, n int) (string, error) {
	if n == 0 || n > r.Len() {
		return "", errPatchBinary
	}
	i := len(b.data) - r.Len()
	_, _ = r.Seek(int64(n), io.SeekCurrent)
	return string(b.data[i : i+n]), nil
}

// copyChunk reads the arguments of a copy and returns that part of src. There
// are four optional offset bytes followed by three optional length bytes.
func copyChunk(r *bytes.Reader, op byte, src string) (string, error) {
	var args [8]byte
	for i := range 7 {
		if op&(1<<i) == 0 {
			continue
		}
		var err error
		args[i], err = r.ReadByte()
		if err != nil {
			return "", errPatchBinary
		}
	}
	off, n := uint64(binary.LittleEndian.Uint32(args[:])), uint64(binary.LittleEndian.Uint32(args[4:]))
	if n == 0 {
		n = gitDeltaDefaultCopySize
	}
	if off+n > uint64(len(src)) {
		return "", errPatchBinary
	}
	return src[off : off+n], nil
}
