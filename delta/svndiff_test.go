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
	instructions := encodeInstructions([]Op{{Kind: OpNew, Length: targetLength}})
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

func TestSvndiffStreamAPI(t *testing.T) {
	var encoded bytes.Buffer
	handler := NewSvndiffWriter(&encoded, 1, zlib.BestSpeed)
	want := []byte("stream contents")
	if _, err := SendContents(want, handler); err != nil {
		t.Fatal(err)
	}
	reader, err := NewSvndiffReader(bytes.NewReader(encoded.Bytes()))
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
