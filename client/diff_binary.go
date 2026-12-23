package client

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"slices"

	"github.com/otuschhoff/go-svn/internal/zlibcompat"
)

const (
	alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_" + "`" + "{|}~"
	lengths  = " ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

// libsvn_diff/binary_diff.c:90-223,247-277: Git's alphabet (not ASCII85),
// padded big-endian words and a single length letter per 52-byte line.
func writeBinaryPatch(ctx context.Context, w io.Writer, old, next []byte) error {
	if _, err := io.WriteString(w, "GIT binary patch"); err != nil {
		return err
	}
	for _, data := range [][]byte{next, old} {
		compressed, err := zlibcompat.Compress(ctx, data)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "\nliteral %d\n", len(data)); err != nil {
			return err
		}
		if err := writeBase85Lines(w, compressed); err != nil {
			return err
		}
	}
	return nil
}

func writeBase85Lines(w io.Writer, data []byte) error {
	var line [67]byte
	for part := range slices.Chunk(data, 52) {
		line[0] = lengths[len(part)]
		end := 1
		for word := range slices.Chunk(part, 4) {
			var padded [4]byte
			copy(padded[:], word)
			v := binary.BigEndian.Uint32(padded[:])
			for j := 4; j >= 0; j-- {
				line[end+j] = alphabet[v%85]
				v /= 85
			}
			end += 5
		}
		line[end] = '\n'
		if _, err := w.Write(line[:end+1]); err != nil {
			return err
		}
	}
	return nil
}
