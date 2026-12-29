package delta

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func BenchmarkApplyWindow(b *testing.B) {
	source := bytes.Repeat([]byte("0123456789abcdef"), MaxWindowSize/16)
	window := Window{SourceLength: len(source), TargetLength: len(source), Ops: []Op{{Kind: OpSource, Length: len(source) / 2}, {Kind: OpTarget, Offset: 0, Length: len(source) / 2}}}
	b.SetBytes(int64(window.TargetLength))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ApplyWindow(source, window); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkApplyOverlappingSourceViews(b *testing.B) {
	sourceData := bytes.Repeat([]byte("0123456789abcdef"), MaxWindowSize/8) // 200 KiB
	winLen := MaxWindowSize
	step := MaxWindowSize / 4
	var wins []Window
	for off := 0; off+winLen <= len(sourceData); off += step {
		wins = append(wins, Window{
			SourceOffset: int64(off),
			SourceLength: winLen,
			TargetLength: 4096,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 4096}},
		})
	}
	b.ReportAllocs()
	var srcReader bytes.Reader
	for b.Loop() {
		srcReader.Reset(sourceData)
		if _, err := Apply(&srcReader, io.Discard, Windows(wins...), nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSendHelpers(b *testing.B) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	strSrc := strings.Repeat("0123456789abcdef", 2048)        // 32 KiB
	strDst := strSrc[:16384] + "modified!" + strSrc[16393:]
	noopHandler := noopWindows{}

	b.Run("SendContents64KiB", func(b *testing.B) {
		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := SendContents(payload, noopHandler); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("SendString32KiB", func(b *testing.B) {
		b.SetBytes(int64(len(strDst)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := SendString(strSrc, strDst, noopHandler); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkGenerateWindows(b *testing.B) {
	source := bytes.Repeat([]byte("0123456789abcdef"), MaxWindowSize/16)
	target := append([]byte(nil), source...)
	copy(target[len(target)/2:], bytes.Repeat([]byte("changed-content!"), len(target)/32))
	b.SetBytes(int64(len(target)))
	b.ReportAllocs()
	for b.Loop() {
		stream := NewTxDeltaStream(bytes.NewReader(source), bytes.NewReader(target))
		for {
			_, err := stream.NextWindow()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}
