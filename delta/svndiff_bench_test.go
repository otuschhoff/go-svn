package delta

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func BenchmarkSvndiffCodec(b *testing.B) {
	source := bytes.Repeat([]byte("0123456789abcdef"), MaxWindowSize/16)
	target := bytes.Clone(source)
	copy(target[1024:], bytes.Repeat([]byte("delta-payload-xyz"), 512))
	win := buildWindow(source, target, 0)

	var encodedV1 bytes.Buffer
	enc, err := NewEncoder(&encodedV1, 1)
	if err != nil {
		b.Fatal(err)
	}
	for i := range 4 {
		w := win
		w.SourceOffset = int64(i * len(source))
		if err := enc.WriteWindow(w); err != nil {
			b.Fatal(err)
		}
	}
	if err := enc.Close(); err != nil {
		b.Fatal(err)
	}
	wireBytes := encodedV1.Bytes()

	b.Run("DecodeV1BytesReader4Windows", func(b *testing.B) {
		b.ReportAllocs()
		var reader bytes.Reader
		for b.Loop() {
			reader.Reset(wireBytes)
			dec, err := NewDecoder(&reader)
			if err != nil {
				b.Fatal(err)
			}
			for {
				_, err := dec.NextWindow()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		}
	})

	literalPayload := bytes.Repeat([]byte("uncompressed-svndiff1-block!"), 2048)
	literalWin := Window{
		TargetLength: len(literalPayload),
		Ops:          []Op{{Kind: OpNew, Offset: 0, Length: len(literalPayload)}},
		NewData:      literalPayload,
	}

	b.Run("EncodeV1Level0NoCompression", func(b *testing.B) {
		b.ReportAllocs()
		var sink bytes.Buffer
		sink.Grow(len(literalPayload) + 128)
		for b.Loop() {
			sink.Reset()
			w := NewSvndiffWriter(&sink, 1, 0)
			if err := w.Window(&literalWin); err != nil {
				b.Fatal(err)
			}
			if err := w.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
