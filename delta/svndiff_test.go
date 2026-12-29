package delta

import (
	"bytes"
	"compress/zlib"
	"errors"
	"io"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestDecodeSvndiff0Golden(t *testing.T) {
	data := []byte{
		'S', 'V', 'N', 0,
		0, 12, 16, 7, 1,
		0x04, 0x00, 0x04, 0x08, 0x81, 0x47, 0x08,
		'd',
	}
	decoder, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	window, err := decoder.NextWindow()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ApplyWindow([]byte("aaaabbbbcccc"), *window)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "aaaaccccdddddddd" {
		t.Fatalf("decoded target = %q", got)
	}
	if _, err := decoder.NextWindow(); !errors.Is(err, io.EOF) {
		t.Fatalf("final NextWindow() error = %v", err)
	}
}

func TestSvndiffRoundTrip(t *testing.T) {
	newData := bytes.Repeat([]byte("compressible-data-"), 80)
	window := Window{
		SourceOffset: 10,
		SourceLength: 4,
		TargetLength: 4 + len(newData),
		Ops: []Op{
			{Kind: OpSource, Offset: 0, Length: 4},
			{Kind: OpNew, Offset: 0, Length: len(newData)},
		},
		NewData: newData,
	}
	for _, version := range []int{0, 1, 2} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			var encoded bytes.Buffer
			encoder, err := NewEncoder(&encoded, version)
			if err != nil {
				t.Fatal(err)
			}
			if writeWindowErr := encoder.WriteWindow(window); writeWindowErr != nil {
				t.Fatal(writeWindowErr)
			}
			if closeErr := encoder.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			decoder, err := NewDecoder(bytes.NewReader(encoded.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := decoder.NextWindow()
			if err != nil {
				t.Fatal(err)
			}
			got, err := ApplyWindow([]byte("base"), *decoded)
			if err != nil {
				t.Fatal(err)
			}
			want := append([]byte("base"), newData...)
			if !bytes.Equal(got, want) {
				t.Fatal("round-trip target differs")
			}
		})
	}
}

func storedSvndiffWindow(version byte, targetLength int, data []byte) []byte {
	if targetLength < 0 {
		panic("negative svndiff fixture length")
	}
	instructions := appendInstructions(nil, []Op{{Kind: OpNew, Length: targetLength}})
	if version != 0 {
		instructions = append(appendVarint(nil, uint64(len(instructions))), instructions...)
		data = append(appendVarint(nil, uint64(len(data))), data...)
	}
	stream := appendVarint([]byte{'S', 'V', 'N', version, 0, 0}, uint64(targetLength))
	stream = appendVarint(stream, uint64(len(instructions)))
	stream = appendVarint(stream, uint64(len(data)))
	stream = append(stream, instructions...)
	return append(stream, data...)
}

func TestSvndiffAcceptsFullWindowWithStoredSections(t *testing.T) {
	want := make([]byte, MaxWindowSize)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(want)
	for _, version := range []byte{1, 2} {
		t.Run(string('0'+version), func(t *testing.T) {
			stream := storedSvndiffWindow(version, len(want), want)
			decoder, err := NewDecoder(bytes.NewReader(stream))
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if _, err := Apply(nil, &got, decoder, nil); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), want) {
				t.Fatal("decoded target differs")
			}
		})
	}
}

func TestSvndiffRejectsOversizedEncodedNewData(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{"encoded", appendVarint([]byte{'S', 'V', 'N', 1, 0, 0, 0, 0}, MaxWindowSize+11)},
		{"raw v0", storedSvndiffWindow(0, MaxWindowSize, make([]byte, MaxWindowSize+5))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoder, err := NewDecoder(bytes.NewReader(test.data))
			if err != nil {
				t.Fatal(err)
			}
			_, err = decoder.NextWindow()
			if decoder.Version() == 0 && errors.Is(err, svn.ErrSvndiffInvalidOps) {
				return
			}
			if !errors.Is(err, svn.ErrSvndiffCorruptWindow) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

type countingChunkWriter struct {
	buf    bytes.Buffer
	writes int
}

func (w *countingChunkWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.buf.Write(p)
}

func TestSvndiffStreamAPI(t *testing.T) {
	var sink countingChunkWriter
	handler := NewSvndiffWriter(&sink, 1, zlib.BestSpeed)
	want := []byte("stream contents")
	if _, err := SendContents(want, handler); err != nil {
		t.Fatal(err)
	}
	if sink.writes != 1 {
		t.Fatalf("writes = %d, want 1 coalesced write for single-window stream", sink.writes)
	}
	reader, err := NewSvndiffReader(bytes.NewReader(sink.buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if _, err := Apply(nil, &got, reader, nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("got %q, want %q", got.Bytes(), want)
	}

	// Zero-window Close still emits the 4-byte svndiff stream header.
	var emptySink countingChunkWriter
	emptyHandler := NewSvndiffWriter(&emptySink, 2, zlib.DefaultCompression)
	if err := emptyHandler.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(emptySink.buf.Bytes(), []byte{'S', 'V', 'N', 2}) || emptySink.writes != 1 {
		t.Fatalf("empty stream = %q (writes=%d), want SVN\\x02 (writes=1)", emptySink.buf.Bytes(), emptySink.writes)
	}
}

func TestSvndiffRejectsMalformedStreams(t *testing.T) {
	oversizedWindow := []byte("SVN\x00")
	oversizedWindow = appendVarint(oversizedWindow, 0)
	oversizedWindow = appendVarint(oversizedWindow, MaxWindowSize+1)
	oversizedWindow = appendVarint(oversizedWindow, 0)
	oversizedWindow = appendVarint(oversizedWindow, 0)
	oversizedWindow = appendVarint(oversizedWindow, 0)
	tests := []struct {
		name string
		data []byte
		code svn.Code
	}{
		{"empty stream", nil, svn.ErrSvndiffInvalidHeader},
		{"bad header", []byte("BAD\x00"), svn.ErrSvndiffInvalidHeader},
		{"unknown version", []byte("SVN\x03"), svn.ErrSvndiffInvalidHeader},
		{"truncated header", []byte("SVN\x00\x00"), svn.ErrSvndiffUnexpectedEnd},
		{"truncated section", []byte("SVN\x00\x00\x00\x01\x01\x00"), svn.ErrSvndiffUnexpectedEnd},
		{"truncated new data", []byte("SVN\x00\x00\x00\x01\x01\x01\x81"), svn.ErrSvndiffUnexpectedEnd},
		{"invalid selector", []byte("SVN\x00\x00\x00\x01\x01\x00\xff"), svn.ErrSvndiffInvalidOps},
		{"truncated instruction length", []byte("SVN\x00\x00\x00\x01\x01\x00\x80"), svn.ErrSvndiffInvalidOps},
		{"zero instruction length", []byte("SVN\x00\x00\x00\x01\x02\x00\x80\x00"), svn.ErrSvndiffInvalidOps},
		{"missing source offset", []byte("SVN\x00\x00\x01\x01\x01\x00\x01"), svn.ErrSvndiffInvalidOps},
		{"oversized window", oversizedWindow, svn.ErrSvndiffCorruptWindow},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoder, err := NewDecoder(bytes.NewReader(test.data))
			if err == nil {
				_, err = decoder.NextWindow()
			}
			if !errors.Is(err, test.code) {
				t.Fatalf("error = %v, want %s", err, test.code)
			}
			if errors.Is(err, io.EOF) {
				t.Fatalf("malformed stream error must not match io.EOF: %v", err)
			}
		})
	}
}

func TestApplyRejectsTruncatedSvndiff(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		code svn.Code
	}{
		{"truncated instruction section", []byte("SVN\x00\x00\x00\x01\x01\x00"), svn.ErrSvndiffUnexpectedEnd},
		{"truncated new data section", []byte("SVN\x00\x00\x00\x01\x01\x01\x81"), svn.ErrSvndiffUnexpectedEnd},
		{"empty zlib section payload", []byte("SVN\x01\x00\x00\x01\x01\x00\x01"), svn.ErrSvndiffInvalidCompressedData},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoder, err := NewDecoder(bytes.NewReader(test.data))
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			_, err = Apply(nil, &got, decoder, nil)
			if !errors.Is(err, test.code) {
				t.Fatalf("Apply() error = %v, want %s", err, test.code)
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("Apply() error = %v, want io.ErrUnexpectedEOF", err)
			}
		})
	}
}

func TestSvndiffRejectsMalformedCompressedSections(t *testing.T) {
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	_, _ = writer.Write([]byte{0x81})
	_ = writer.Close()
	zlibWithTrailingData := append(compressed.Bytes(), 0xff)
	tests := []struct {
		name    string
		version byte
		section []byte
	}{
		{"zlib trailing data", 1, append([]byte{1}, zlibWithTrailingData...)},
		{"lz4 zero offset", 2, []byte{5, 0x10, 'a', 0, 0}},
		{"lz4 truncated length", 2, []byte{16, 0xf0}},
		{"lz4 output mismatch", 2, []byte{2, 0x10, 'a'}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data := appendVarint([]byte{'S', 'V', 'N', test.version, 0, 0, 1}, uint64(len(test.section)))
			data = append(data, 0)
			data = append(data, test.section...)
			decoder, err := NewDecoder(bytes.NewReader(data))
			if err == nil {
				_, err = decoder.NextWindow()
			}
			if !errors.Is(err, svn.ErrSvndiffInvalidCompressedData) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func FuzzDecoder(f *testing.F) {
	f.Add(storedSvndiffWindow(2, 3, []byte("abc")))
	f.Add([]byte("SVN\x00"))
	f.Add([]byte("SVN\x01\x00\x00\x00\x01\x00\x81"))
	f.Add(append([]byte("SVN\x00"), make([]byte, 5*1001)...))
	f.Fuzz(func(t *testing.T, data []byte) {
		decoder, err := NewDecoder(bytes.NewReader(data))
		if err != nil {
			return
		}
		maxWindows := (len(data) - 4) / 5
		for count := 0; count <= maxWindows; count++ {
			_, err := decoder.NextWindow()
			if err != nil {
				return
			}
		}
		t.Fatal("decoder accepted more windows than fit in bounded input")
	})
}

func TestDecoderSourceViewMonotonicityConformity(t *testing.T) {
	t.Parallel()

	encodeSeq := func(t *testing.T, wins ...Window) []byte {
		t.Helper()
		var buf bytes.Buffer
		enc, err := NewEncoder(&buf, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range wins {
			if err := enc.WriteWindow(w); err != nil {
				t.Fatal(err)
			}
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	// 1. Valid per svndiff.c:663: a literal-only window (SourceLength == 0,
	// SourceOffset == 0) after a non-zero source view [100, 150), followed by a
	// forward source view [150, 180).
	validSeq := encodeSeq(t,
		Window{
			SourceOffset: 100,
			SourceLength: 50,
			TargetLength: 10,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 10}},
		},
		Window{
			SourceOffset: 0,
			SourceLength: 0,
			TargetLength: 5,
			Ops:          []Op{{Kind: OpNew, Offset: 0, Length: 5}},
			NewData:      []byte("hello"),
		},
		Window{
			SourceOffset: 150,
			SourceLength: 30,
			TargetLength: 10,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 10}},
		},
	)
	dec, err := NewDecoder(bytes.NewReader(validSeq))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err = dec.NextWindow(); err != nil {
			t.Fatalf("window %d: unexpected error %v", i, err)
		}
	}
	if _, err = dec.NextWindow(); !errors.Is(err, io.EOF) {
		t.Fatalf("after 3 windows = %v, want io.EOF", err)
	}

	// 2. Valid per svndiff.c:663-678: an empty-source window at [0,0) resets
	// last_sview to (0,0), so [0,50) -> [0,0) -> [10,40) is accepted by Apache.
	resetByEmpty := encodeSeq(t,
		Window{
			SourceOffset: 0,
			SourceLength: 50,
			TargetLength: 10,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 10}},
		},
		Window{
			SourceOffset: 0,
			SourceLength: 0,
			TargetLength: 3,
			Ops:          []Op{{Kind: OpNew, Offset: 0, Length: 3}},
			NewData:      []byte("lit"),
		},
		Window{
			SourceOffset: 10,
			SourceLength: 30,
			TargetLength: 10,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 10}},
		},
	)
	dec2, err := NewDecoder(bytes.NewReader(resetByEmpty))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err = dec2.NextWindow(); err != nil {
			t.Fatalf("[0,50)->[0,0)->[10,40) window %d: unexpected error %v", i, err)
		}
	}
	if _, err = dec2.NextWindow(); !errors.Is(err, io.EOF) {
		t.Fatalf("[0,50)->[0,0)->[10,40) EOF = %v, want io.EOF", err)
	}

	// 3. Invalid per svndiff.c:663-678: an empty-source window at [100,100)
	// advances last_sview to (100,0), so [0,10) -> [100,100) -> [50,110) must
	// fail with ErrSvndiffBackwardView (50 < 100).
	emptyAdvancesView := encodeSeq(t,
		Window{
			SourceOffset: 0,
			SourceLength: 10,
			TargetLength: 5,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 5}},
		},
		Window{
			SourceOffset: 100,
			SourceLength: 0,
			TargetLength: 3,
			Ops:          []Op{{Kind: OpNew, Offset: 0, Length: 3}},
			NewData:      []byte("lit"),
		},
		Window{
			SourceOffset: 50,
			SourceLength: 60,
			TargetLength: 5,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 5}},
		},
	)
	dec2b, err := NewDecoder(bytes.NewReader(emptyAdvancesView))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = dec2b.NextWindow(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = dec2b.NextWindow(); !errors.Is(err, svn.ErrSvndiffBackwardView) {
		t.Fatalf("[0,10)->[100,100)->[50,110) = %v, want ErrSvndiffBackwardView", err)
	}

	// 3. Invalid per svndiff.c:664-665: start advances (10 -> 15) while right
	// edge shrinks ([10, 60) -> [15, 55)).
	shrinkingEnd := encodeSeq(t,
		Window{
			SourceOffset: 10,
			SourceLength: 50,
			TargetLength: 10,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 10}},
		},
		Window{
			SourceOffset: 15,
			SourceLength: 40,
			TargetLength: 10,
			Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 10}},
		},
	)
	dec3, err := NewDecoder(bytes.NewReader(shrinkingEnd))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = dec3.NextWindow(); err != nil {
		t.Fatal(err)
	}
	if _, err = dec3.NextWindow(); !errors.Is(err, svn.ErrSvndiffBackwardView) {
		t.Fatalf("shrinking right-edge source view = %v, want ErrSvndiffBackwardView", err)
	}
}

func TestEncoderValidatesSequentialCompleteNewData(t *testing.T) {
	t.Parallel()
	invalidCases := []struct {
		name string
		win  Window
	}{
		{
			name: "trailing unreferenced NewData bytes",
			win: Window{
				TargetLength: 3,
				Ops:          []Op{{Kind: OpNew, Offset: 0, Length: 3}},
				NewData:      []byte("abcdef"),
			},
		},
		{
			name: "non-zero first OpNew offset",
			win: Window{
				TargetLength: 3,
				Ops:          []Op{{Kind: OpNew, Offset: 2, Length: 3}},
				NewData:      []byte("abcde"),
			},
		},
		{
			name: "overlapping OpNew offsets",
			win: Window{
				TargetLength: 4,
				Ops: []Op{
					{Kind: OpNew, Offset: 0, Length: 2},
					{Kind: OpNew, Offset: 1, Length: 2},
				},
				NewData: []byte("abc"),
			},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			enc, err := NewEncoder(&out, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err = enc.WriteWindow(tc.win); !errors.Is(err, svn.ErrSvndiffInvalidOps) {
				t.Fatalf("WriteWindow(%s) = %v, want ErrSvndiffInvalidOps", tc.name, err)
			}
		})
	}

	// Valid interleaved OpNew + OpSource + OpNew round-trips across v0, v1, v2.
	interleaved := Window{
		SourceOffset: 0,
		SourceLength: 4,
		TargetLength: 11,
		Ops: []Op{
			{Kind: OpNew, Offset: 0, Length: 3},
			{Kind: OpSource, Offset: 0, Length: 4},
			{Kind: OpNew, Offset: 3, Length: 4},
		},
		NewData: []byte("prepost"),
	}
	for _, ver := range []int{0, 1, 2} {
		var out bytes.Buffer
		enc, err := NewEncoder(&out, ver)
		if err != nil {
			t.Fatal(err)
		}
		if err = enc.WriteWindow(interleaved); err != nil {
			t.Fatalf("v%d WriteWindow: %v", ver, err)
		}
		if err = enc.Close(); err != nil {
			t.Fatal(err)
		}
		dec, err := NewDecoder(&out) // exercises *bytes.Buffer svndiffInput path
		if err != nil {
			t.Fatal(err)
		}
		w, err := dec.NextWindow()
		if err != nil {
			t.Fatal(err)
		}
		got, err := ApplyWindow([]byte("SRC!"), *w)
		if err != nil || string(got) != "preSRC!post" {
			t.Fatalf("v%d reconstructed = (%q, %v), want %q", ver, got, err, "preSRC!post")
		}
	}
}

func TestSvndiffCompressionLevelsLargeInstructionStreamAndClosedEncoder(t *testing.T) {
	t.Parallel()

	// 1. Exercise CompressionLevelNone (0), Default (5), Max (9), HuffmanOnly (-2)
	// and verify plain non-ByteScanner io.Reader fallback via io.LimitReader.
	payload := bytes.Repeat([]byte("svndiff1-level-test-payload!"), 40)
	win := Window{
		TargetLength: len(payload),
		Ops:          []Op{{Kind: OpNew, Offset: 0, Length: len(payload)}},
		NewData:      payload,
	}
	for _, level := range []int{zlib.HuffmanOnly, CompressionLevelNone, CompressionLevelDefault, CompressionLevelMax} {
		var buf bytes.Buffer
		w := NewSvndiffWriter(&buf, 1, level)
		if err := w.Window(&win); err != nil {
			t.Fatalf("level %d Window: %v", level, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("level %d Close: %v", level, err)
		}
		// Wrap in LimitReader to exercise non-ByteScanner bufio.Reader wrapping.
		raw := buf.Bytes()
		dec, err := NewDecoder(io.LimitReader(bytes.NewReader(raw), int64(len(raw))))
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := dec.NextWindow()
		if err != nil {
			t.Fatalf("level %d NextWindow: %v", level, err)
		}
		if !bytes.Equal(decoded.NewData, payload) {
			t.Fatalf("level %d payload mismatch", level)
		}
	}

	// 2. Instruction section > maxEagerSectionAlloc (64 KiB): 40,000 2-byte
	// OpSource instructions (~80 KiB) must stream incrementally across v0/v1/v2.
	const opCount = 40_000
	ops := make([]Op, opCount)
	for i := range ops {
		ops[i] = Op{Kind: OpSource, Offset: i % 16, Length: 1}
	}
	largeInstrWin := Window{
		SourceLength: 16,
		TargetLength: opCount,
		Ops:          ops,
	}
	for _, ver := range []int{0, 1, 2} {
		var buf bytes.Buffer
		enc, err := NewEncoder(&buf, ver)
		if err != nil {
			t.Fatal(err)
		}
		if err = enc.WriteWindow(largeInstrWin); err != nil {
			t.Fatalf("v%d large instr WriteWindow: %v", ver, err)
		}
		// Write after Close must fail with errSvndiffEncoderClosed.
		if err = enc.Close(); err != nil {
			t.Fatal(err)
		}
		if err = enc.Close(); err != nil {
			t.Fatalf("idempotent second Close = %v", err)
		}
		if err = enc.WriteWindow(largeInstrWin); !errors.Is(err, errSvndiffEncoderClosed) {
			t.Fatalf("WriteWindow after Close = %v, want errSvndiffEncoderClosed", err)
		}

		dec, err := NewDecoder(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := dec.NextWindow()
		if err != nil {
			t.Fatalf("v%d large instr NextWindow: %v", ver, err)
		}
		if len(decoded.Ops) != opCount {
			t.Fatalf("v%d decoded ops = %d, want %d", ver, len(decoded.Ops), opCount)
		}
	}

	// 3. Truncated wire packet claiming maxInstructionSectionSize (2.15 MiB)
	// fails cleanly with ErrSvndiffUnexpectedEnd + io.ErrUnexpectedEOF.
	var claimHuge []byte
	claimHuge = append(claimHuge, 'S', 'V', 'N', 1)
	claimHuge = appendVarint(claimHuge, 0)                         // sview_offset
	claimHuge = appendVarint(claimHuge, 1)                         // sview_len
	claimHuge = appendVarint(claimHuge, 1)                         // tview_len
	claimHuge = appendVarint(claimHuge, maxInstructionSectionSize) // 2.15 MiB claim
	claimHuge = appendVarint(claimHuge, 0)                         // newlen
	claimHuge = append(claimHuge, 1, 2, 3, 4)                      // truncated payload
	decHuge, err := NewDecoder(bytes.NewReader(claimHuge))
	if err != nil {
		t.Fatal(err)
	}
	_, err = decHuge.NextWindow()
	if !errors.Is(err, svn.ErrSvndiffUnexpectedEnd) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated huge section = %v, want ErrSvndiffUnexpectedEnd + ErrUnexpectedEOF", err)
	}

	// 4. Oversized synthetic in-process window trims Encoder scratch buffers
	// back instead of pinning multi-MiB slices across subsequent windows.
	bigSynthetic := make([]byte, maxRetainedEncoderBufCap+1024)
	var sink bytes.Buffer
	encBig, err := NewEncoder(&sink, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = encBig.WriteWindow(Window{
		TargetLength: len(bigSynthetic),
		Ops:          []Op{{Kind: OpNew, Offset: 0, Length: len(bigSynthetic)}},
		NewData:      bigSynthetic,
	}); err != nil {
		t.Fatal(err)
	}
	if cap(encBig.windowBuf) > maxRetainedEncoderBufCap {
		t.Fatalf("Encoder retained %d bytes > maxRetainedEncoderBufCap (%d)", cap(encBig.windowBuf), maxRetainedEncoderBufCap)
	}
}
