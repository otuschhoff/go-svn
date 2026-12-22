package client

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
)

type binaryBlock struct {
	delta bool
	data  []byte
}

var errPatchBinary = errors.New("invalid Git binary patch")

// Bound both decompression and Git delta expansion before allocating output.
const maxPatchBinary = 256 << 20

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
		compressed, err = appendBinaryLine(compressed, s)
		if err != nil {
			return block, 0, err
		}
	}
	r, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return block, 0, errctx.Wrap("open compressed patch block", err)
	}
	defer r.Close()
	block.data, err = io.ReadAll(io.LimitReader(r, int64(n)+1))
	if err != nil || len(block.data) != n {
		return block, 0, errPatchBinary
	}
	return block, i, nil
}

func appendBinaryLine(compressed []byte, s string) ([]byte, error) {
	count := strings.IndexByte(lengths, s[0])
	if count < 1 || len(s) != 1+5*((count+3)/4) {
		return nil, errPatchBinary
	}
	end := len(compressed) + count
	for j := 1; j < len(s); j += 5 {
		var v uint64
		for k := range 5 {
			digit := strings.IndexByte(alphabet, s[j+k])
			if digit < 0 {
				return nil, errPatchBinary
			}
			v = v*85 + uint64(digit)
		}
		if v > 0xffffffff {
			return nil, errPatchBinary
		}
		compressed = binary.BigEndian.AppendUint32(compressed, uint32(v))
	}
	return compressed[:end], nil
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
	for r.Len() > 0 {
		if err := applyDeltaOp(r, b.data, src, &out); err != nil {
			return "", err
		}
		if out.Len() > int(size) {
			return "", errPatchBinary
		}
	}
	if out.Len() != int(size) {
		return "", errPatchBinary
	}
	return out.String(), nil
}

func applyDeltaOp(r *bytes.Reader, data []byte, src string, out *strings.Builder) error {
	op, err := r.ReadByte()
	if err != nil || op == 0 {
		return errPatchBinary
	}
	if op < 128 {
		if int(op) > r.Len() {
			return errPatchBinary
		}
		i := len(data) - r.Len()
		out.Write(data[i : i+int(op)])
		if _, err = r.Seek(int64(op), io.SeekCurrent); err != nil {
			return errPatchBinary
		}
		return nil
	}
	// Copy has four optional offset bytes followed by three optional length bytes.
	var args [8]byte
	for i := range 7 {
		if op&(1<<i) == 0 {
			continue
		}
		args[i], err = r.ReadByte()
		if err != nil {
			return errPatchBinary
		}
	}
	off, n := uint64(binary.LittleEndian.Uint32(args[:])), uint64(binary.LittleEndian.Uint32(args[4:]))
	if n == 0 {
		n = 65536
	}
	if off+n > uint64(len(src)) {
		return errPatchBinary
	}
	out.WriteString(src[off : off+n])
	return nil
}
