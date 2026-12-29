package delta

import (
	"bytes"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestApplyWindow(t *testing.T) {
	window := Window{
		SourceLength: 6,
		TargetLength: 16,
		Ops: []Op{
			{Kind: OpSource, Offset: 0, Length: 4},
			{Kind: OpSource, Offset: 4, Length: 2},
			{Kind: OpNew, Offset: 0, Length: 4},
			{Kind: OpTarget, Offset: 6, Length: 6},
		},
		NewData: []byte("wxyz"),
	}
	got, err := ApplyWindow([]byte("abcdef"), window)
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte("abcdefwxyzwxyzwx"); !bytes.Equal(got, want) {
		t.Fatalf("ApplyWindow() = %q, want %q", got, want)
	}
}

func TestApplyWindowOverlappingTargetCopy(t *testing.T) {
	window := Window{
		TargetLength: 12,
		Ops: []Op{
			{Kind: OpNew, Offset: 0, Length: 5},
			{Kind: OpTarget, Offset: 0, Length: 7},
		},
		NewData: []byte("world"),
	}
	got, err := ApplyWindow(nil, window)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "worldworldwo" {
		t.Fatalf("ApplyWindow() = %q", got)
	}
}

func TestApplyWindowRejectsInvalidOperations(t *testing.T) {
	tests := []Window{
		{SourceLength: 1, TargetLength: 2, Ops: []Op{{Kind: OpSource, Length: 2}}},
		{TargetLength: 1, Ops: []Op{{Kind: OpTarget, Length: 1}}},
		{TargetLength: 2, Ops: []Op{{Kind: OpNew, Length: 1}}, NewData: []byte("a")},
		{TargetLength: 1, Ops: []Op{{Kind: 99, Length: 1}}},
	}
	for _, window := range tests {
		if _, err := ApplyWindow(make([]byte, window.SourceLength), window); !errors.Is(err, svn.ErrSvndiffInvalidOps) {
			t.Errorf("ApplyWindow(%+v) error = %v", window, err)
		}
	}
}

func TestApplyStreamsWindowsAndChecksMD5(t *testing.T) {
	source := bytes.NewReader([]byte("0123456789"))
	windows := Windows(
		Window{SourceOffset: 2, SourceLength: 3, TargetLength: 3, Ops: []Op{{Kind: OpSource, Length: 3}}},
		Window{TargetLength: 3, Ops: []Op{{Kind: OpNew, Length: 3}}, NewData: []byte("abc")},
	)
	var target bytes.Buffer
	expected := svn.Sum(svn.ChecksumMD5, []byte("234abc"))
	actual, err := Apply(source, &target, windows, &expected)
	if err != nil {
		t.Fatal(err)
	}
	if target.String() != "234abc" || !actual.Equal(expected) {
		t.Fatalf("Apply() wrote %q with checksum %s", target.String(), actual.Hex())
	}
}

func TestApplyRejectsInvalidWindowLengthsWithoutPanic(t *testing.T) {
	tests := []struct {
		name   string
		window Window
		code   svn.Code
	}{
		{"negative source length", Window{SourceLength: -1}, svn.ErrSvndiffInvalidOps},
		{"negative target length", Window{TargetLength: -1}, svn.ErrSvndiffInvalidOps},
		{"oversized source length", Window{SourceLength: MaxWindowSize + 1}, svn.ErrSvndiffCorruptWindow},
		{"oversized target length", Window{TargetLength: MaxWindowSize + 1}, svn.ErrSvndiffCorruptWindow},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			_, err := Apply(bytes.NewReader(nil), &out, Windows(tc.window), nil)
			if !errors.Is(err, tc.code) {
				t.Fatalf("Apply(%+v) error = %v, want %v", tc.window, err, tc.code)
			}
		})
	}
	if _, err := Apply(nil, nil, nil, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Apply(nil windows) error = %v, want ErrIncorrectParams", err)
	}
	expected := svn.Sum(svn.ChecksumMD5, []byte("abc"))
	actual, err := Apply(nil, nil, Windows(Window{TargetLength: 3, Ops: []Op{{Kind: OpNew, Length: 3}}, NewData: []byte("abc")}), &expected)
	if err != nil || !actual.Equal(expected) {
		t.Fatalf("Apply(nil target) = (%s, %v), want %s", actual.Hex(), err, expected.Hex())
	}
}

func TestApplyWindowOverlappingTargetCopyPatterns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		prefix string
		seed   string
		repeat int
	}{
		{"single-byte RLE 100KiB", "", "Z", MaxWindowSize - 1},
		{"prime period non-power-of-two", "HDR:", "abcdefg", 1000},
		{"exact power-of-two doubling", ">>", "xy", 256},
		{"short overlap smaller than period", "p", "12345", 3},
		{"overlap of length 1", "", "ab", 1},
	}
	reused := make([]byte, 0, MaxWindowSize)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newData := []byte(tc.prefix + tc.seed)
			offset := len(tc.prefix)
			window := Window{
				TargetLength: len(newData) + tc.repeat,
				Ops: []Op{
					{Kind: OpNew, Offset: 0, Length: len(newData)},
					{Kind: OpTarget, Offset: offset, Length: tc.repeat},
				},
				NewData: newData,
			}
			got, err := ApplyWindowInto(reused, nil, window)
			if err != nil {
				t.Fatal(err)
			}
			var want bytes.Buffer
			want.WriteString(tc.prefix)
			want.WriteString(tc.seed)
			for i := range tc.repeat {
				want.WriteByte(tc.seed[i%len(tc.seed)])
			}
			if !bytes.Equal(got, want.Bytes()) {
				t.Fatalf("len(got)=%d, len(want)=%d, mismatch", len(got), want.Len())
			}
		})
	}
}

func TestWindowValidateSourceOffsetOverflow(t *testing.T) {
	t.Parallel()
	overflow := Window{
		SourceOffset: math.MaxInt64,
		SourceLength: 1,
		TargetLength: 1,
		Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 1}},
	}
	if err := overflow.Validate(); !errors.Is(err, svn.ErrSvndiffInvalidOps) {
		t.Fatalf("overflow Validate() = %v, want ErrSvndiffInvalidOps", err)
	}
	boundary := Window{
		SourceOffset: math.MaxInt64 - 4,
		SourceLength: 4,
		TargetLength: 4,
		Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 4}},
	}
	if err := boundary.Validate(); err != nil {
		t.Fatalf("boundary Validate() = %v, want nil", err)
	}
}

func TestXdeltaRollingHashMatchesAfterNonMatchAndJump(t *testing.T) {
	t.Parallel()
	source := make([]byte, 4096)
	for i := range source {
		source[i] = byte((i*31 + 17) & 0xff)
	}
	// Construct target: non-matching header (100 bytes), matched span from source[500:700],
	// non-matching gap (90 bytes), matched span from source[2000:2300], non-matching tail (70 bytes).
	var target bytes.Buffer
	for i := range 100 {
		target.WriteByte(byte(255 - i))
	}
	target.Write(source[500:700])
	for i := range 90 {
		target.WriteByte(byte(200 - i))
	}
	target.Write(source[2000:2300])
	for i := range 70 {
		target.WriteByte(byte(150 - i))
	}

	window := buildWindow(source, target.Bytes(), 0)
	reconstructed, err := ApplyWindow(source, window)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reconstructed, target.Bytes()) {
		t.Fatalf("reconstructed mismatch: got %d bytes, want %d bytes", len(reconstructed), target.Len())
	}
	sourceCopies := 0
	for _, op := range window.Ops {
		if op.Kind == OpSource {
			sourceCopies += op.Length
		}
	}
	if sourceCopies < 500 {
		t.Fatalf("expected rolling hash to copy at least 500 source bytes, got %d (ops: %+v)", sourceCopies, window.Ops)
	}
}

type countingReadSeeker struct {
	r         *bytes.Reader
	seeks     int
	bytesRead int
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.bytesRead += n
	return n, err
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	c.seeks++
	return c.r.Seek(offset, whence)
}

type nilWindowReader struct{}

func (nilWindowReader) NextWindow() (*Window, error) { return nil, nil }

func TestApplyConformityBackwardViewIncompleteSourceAndBufferReuse(t *testing.T) {
	t.Parallel()

	// 1. Non-MD5 expectedMD5 is rejected upfront with ErrBadChecksumKind.
	if _, err := Apply(nil, nil, Windows(), &svn.EmptySHA1); !errors.Is(err, svn.ErrBadChecksumKind) {
		t.Fatalf("Apply(SHA1 expected) = %v, want ErrBadChecksumKind", err)
	}

	// 2. Nil *Window from a buggy WindowReader before io.EOF returns ErrSvndiffCorruptWindow;
	// nil *sliceWindowReader returns io.EOF cleanly.
	if _, err := Apply(nil, nil, nilWindowReader{}, nil); !errors.Is(err, svn.ErrSvndiffCorruptWindow) {
		t.Fatalf("Apply(nilWindowReader) = %v, want ErrSvndiffCorruptWindow", err)
	}
	var nilSliceReader *sliceWindowReader
	if w, err := nilSliceReader.NextWindow(); w != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("nil sliceWindowReader.NextWindow() = (%v, %v), want (nil, io.EOF)", w, err)
	}

	// 3. Truncated source (both 0-byte immediate EOF and mid-window short read)
	// returns ErrIncompleteData + io.ErrUnexpectedEOF and never matches io.EOF.
	winNeed10 := Window{
		SourceOffset: 0,
		SourceLength: 10,
		TargetLength: 10,
		Ops:          []Op{{Kind: OpSource, Offset: 0, Length: 10}},
	}
	for _, src := range [][]byte{nil, []byte("short")} {
		_, err := Apply(bytes.NewReader(src), io.Discard, Windows(winNeed10), nil)
		if !errors.Is(err, svn.ErrIncompleteData) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Apply(len=%d) = %v, want ErrIncompleteData + ErrUnexpectedEOF", len(src), err)
		}
		if errors.Is(err, io.EOF) {
			t.Fatalf("truncated source error must not match io.EOF: %v", err)
		}
	}

	// 4. Backward-sliding source views (start moves left, right edge shrinks, or
	// smuggled backward after SourceLength == 0) fail with ErrSvndiffBackwardView.
	fullSrc := bytes.Repeat([]byte("abcdefghij"), 10)
	backwardCases := [][]Window{
		{
			{SourceOffset: 20, SourceLength: 10, TargetLength: 5, Ops: []Op{{Kind: OpSource, Length: 5}}},
			{SourceOffset: 15, SourceLength: 20, TargetLength: 5, Ops: []Op{{Kind: OpSource, Length: 5}}},
		},
		{
			{SourceOffset: 20, SourceLength: 20, TargetLength: 5, Ops: []Op{{Kind: OpSource, Length: 5}}},
			{SourceOffset: 25, SourceLength: 10, TargetLength: 5, Ops: []Op{{Kind: OpSource, Length: 5}}},
		},
		{
			{SourceOffset: 20, SourceLength: 20, TargetLength: 5, Ops: []Op{{Kind: OpSource, Length: 5}}},
			{SourceOffset: 0, SourceLength: 0, TargetLength: 3, Ops: []Op{{Kind: OpNew, Length: 3}}, NewData: []byte("lit")},
			{SourceOffset: 10, SourceLength: 35, TargetLength: 5, Ops: []Op{{Kind: OpSource, Length: 5}}},
		},
	}
	for idx, seq := range backwardCases {
		if _, err := Apply(bytes.NewReader(fullSrc), io.Discard, Windows(seq...), nil); !errors.Is(err, svn.ErrSvndiffBackwardView) {
			t.Fatalf("backward case %d = %v, want ErrSvndiffBackwardView", idx, err)
		}
	}

	// 5. Overlapping, repeated, literal-interleaved, and contiguous forward
	// windows reuse buffered source bytes without redundant Seek/Read calls,
	// even when source starts pre-seeked away from 0.
	raw := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	br := bytes.NewReader(raw)
	_, _ = br.Seek(30, io.SeekStart)
	counted := &countingReadSeeker{r: br}
	var out bytes.Buffer
	seq := Windows(
		// [0, 10) -> initial seek to 0 + read 10 bytes
		Window{SourceOffset: 0, SourceLength: 10, TargetLength: 4, Ops: []Op{{Kind: OpSource, Offset: 6, Length: 4}}},
		// [4, 14) -> overlaps [4, 10), reads only 4 new bytes [10, 14), 0 seeks
		Window{SourceOffset: 4, SourceLength: 10, TargetLength: 4, Ops: []Op{{Kind: OpSource, Offset: 6, Length: 4}}},
		// [4, 14) -> identical view, 0 reads, 0 seeks
		Window{SourceOffset: 4, SourceLength: 10, TargetLength: 2, Ops: []Op{{Kind: OpSource, Offset: 0, Length: 2}}},
		// literal-only window -> 0 reads, 0 seeks
		Window{SourceOffset: 0, SourceLength: 0, TargetLength: 1, Ops: []Op{{Kind: OpNew, Length: 1}}, NewData: []byte("-")},
		// [14, 18) -> contiguous with cursor 14, reads 4 bytes, 0 seeks
		Window{SourceOffset: 14, SourceLength: 4, TargetLength: 4, Ops: []Op{{Kind: OpSource, Offset: 0, Length: 4}}},
	)
	wantOut := "6789ABCD45-EFGH"
	wantSum := svn.Sum(svn.ChecksumMD5, []byte(wantOut))
	gotSum, err := Apply(counted, &out, seq, &wantSum)
	if err != nil {
		t.Fatalf("Apply(overlapping reuse): %v", err)
	}
	if out.String() != wantOut || !gotSum.Equal(wantSum) {
		t.Fatalf("Apply output = (%q, %s), want (%q, %s)", out.String(), gotSum.Hex(), wantOut, wantSum.Hex())
	}
	if counted.seeks != 1 || counted.bytesRead != 18 {
		t.Fatalf("source I/O = (seeks=%d, bytesRead=%d), want (seeks=1, bytesRead=18)", counted.seeks, counted.bytesRead)
	}
}
