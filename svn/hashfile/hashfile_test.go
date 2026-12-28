package hashfile

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestWriteFlushError(t *testing.T) {
	reader, writer := io.Pipe()
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	err := Write(writer, nil)
	if !errors.Is(err, io.ErrClosedPipe) || err.Error() != io.ErrClosedPipe.Error() {
		t.Fatalf("unexpected write error: %v", err)
	}
}

func TestReadWrite(t *testing.T) {
	fixture := "K 7\nsvn:log\nV 11\nline1\nline2\nK 10\nsvn:author\nV 3\noli\nEND\n"
	properties, err := Read(strings.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(properties["svn:log"]); got != "line1\nline2" {
		t.Fatalf("svn:log = %q", got)
	}
	var encoded bytes.Buffer
	if writeErr := Write(&encoded, properties); writeErr != nil {
		t.Fatal(writeErr)
	}
	want := "K 10\nsvn:author\nV 3\noli\nK 7\nsvn:log\nV 11\nline1\nline2\nEND\n"
	if encoded.String() != want {
		t.Fatalf("Write = %q, want %q", encoded.String(), want)
	}
	roundTrip, err := Read(&encoded)
	if err != nil || !equalProps(properties, roundTrip) {
		t.Fatalf("round trip = %#v, %v", roundTrip, err)
	}
}

func TestReadCRLFRecords(t *testing.T) {
	fixture := "K 3\r\nkey\r\nV 5\r\nvalue\r\nEND\r\n"
	properties, err := Read(strings.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(properties["key"]); got != "value" {
		t.Fatalf("value = %q", got)
	}
}

func TestReadSVNAdminRevpropsFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/revprops-0")
	if err != nil {
		t.Fatal(err)
	}
	properties, err := Read(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(properties["svn:date"]); got != "2026-09-05T16:48:12.273626Z" {
		t.Fatalf("svn:date = %q", got)
	}
}

func TestReadIncremental(t *testing.T) {
	base := svn.Props{"delete": []byte("old"), "replace": []byte("old"), "keep": []byte("yes")}
	fixture := "D 6\ndelete\nK 7\nreplace\nV 3\nnew\nK 6\nbinary\nV 4\n\x00\n\xffx\nEND\n"
	properties, err := ReadIncremental(strings.NewReader(fixture), base)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := properties["delete"]; exists || string(properties["replace"]) != "new" || string(properties["keep"]) != "yes" || !bytes.Equal(properties["binary"], []byte{0, '\n', 0xff, 'x'}) {
		t.Fatalf("incremental result = %#v", properties)
	}
	if string(base["delete"]) != "old" || string(base["replace"]) != "old" {
		t.Fatalf("base was mutated: %#v", base)
	}
}

func TestReadRejectsMalformedInput(t *testing.T) {
	tests := []struct {
		name  string
		input string
		code  svn.Code
	}{
		{"empty", "", svn.ErrIncompleteData},
		{"truncated header", "K 3", svn.ErrIncompleteData},
		{"unknown record", "X 1\na\nEND\n", svn.ErrMalformedFile},
		{"negative length", "K -1\n", svn.ErrMalformedFile},
		{"positive sign", "K +1\n", svn.ErrMalformedFile},
		{"empty length", "K \n", svn.ErrMalformedFile},
		{"nondecimal length", "K x\n", svn.ErrMalformedFile},
		{"missing payload", "K 3\nab", svn.ErrIncompleteData},
		{"missing payload newline", "K 3\nabcX", svn.ErrMalformedFile},
		{"key without value", "K 1\na\nEND\n", svn.ErrMalformedFile},
		{"value first", "V 1\na\nEND\n", svn.ErrMalformedFile},
		{"delete in full", "D 1\na\nEND\n", svn.ErrMalformedFile},
		{"oversize", "K 67108865\n", svn.ErrMalformedFile},
		{"oversize header", "K " + strings.Repeat("0", 130) + "1\n", svn.ErrMalformedFile},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Read(strings.NewReader(test.input))
			if !errors.Is(err, test.code) {
				t.Fatalf("Read error = %v, want %v", err, test.code)
			}
		})
	}
}

func TestReadPreservesBufferedReaderPosition(t *testing.T) {
	stream := bufio.NewReader(strings.NewReader("K 1\na\nV 1\n1\nEND\nK 1\nb\nV 1\n2\nEND\n"))
	first, err := Read(stream)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ReadIncremental(stream, first)
	if err != nil {
		t.Fatal(err)
	}
	if string(second["a"]) != "1" || string(second["b"]) != "2" {
		t.Fatalf("combined props = %#v", second)
	}
}

func TestNilIOAndRemainingBytesBudget(t *testing.T) {
	if _, err := Read(nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("Read(nil) = %v, want ErrIncorrectParams", err)
	}
	if _, err := ReadIncremental(nil, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("ReadIncremental(nil) = %v, want ErrIncorrectParams", err)
	}
	if err := Write(nil, svn.Props{"a": []byte("1")}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("Write(nil) = %v, want ErrIncorrectParams", err)
	}
	// readRecord must reject lengths exceeding remainingBytes before allocating payload.
	br := bufio.NewReader(strings.NewReader("K 100\n"))
	if _, _, err := readRecord(br, 50, nil); !errors.Is(err, svn.ErrMalformedFile) {
		t.Errorf("readRecord(exceeds budget) = %v, want ErrMalformedFile", err)
	}

	// Typed-nil readers and writers (including *bufio.Reader and *bufio.Writer)
	// must return ErrIncorrectParams without dereferencing nil pointers.
	var nilBufReader *bufio.Reader
	var nilBytesReader *bytes.Reader
	for _, r := range []io.Reader{nilBufReader, nilBytesReader} {
		if _, err := Read(r); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Read(%T(nil)) = %v, want ErrIncorrectParams", r, err)
		}
		if _, err := ReadIncremental(r, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("ReadIncremental(%T(nil)) = %v, want ErrIncorrectParams", r, err)
		}
	}
	var nilBufWriter *bufio.Writer
	var nilBytesBuffer *bytes.Buffer
	for _, w := range []io.Writer{nilBufWriter, nilBytesBuffer} {
		if err := Write(w, svn.Props{"a": []byte("1")}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Write(%T(nil)) = %v, want ErrIncorrectParams", w, err)
		}
	}

	// Keys longer than keyScratchBytes (128B) fall back cleanly to heap allocation.
	longKey := strings.Repeat("k", 200)
	var longBuf bytes.Buffer
	if err := Write(&longBuf, svn.Props{longKey: []byte("val")}); err != nil {
		t.Fatal(err)
	}
	longProps, err := Read(&longBuf)
	if err != nil || string(longProps[longKey]) != "val" {
		t.Fatalf("Read(200-byte key) = (%v, %v)", longProps, err)
	}
}

func FuzzRead(f *testing.F) {
	f.Add([]byte("END\n"))
	f.Add([]byte("K 1\na\nV 1\nb\nEND\n"))
	f.Fuzz(func(_ *testing.T, input []byte) {
		_, _ = Read(bytes.NewReader(input))
	})
}

func BenchmarkReadWrite(b *testing.B) {
	props := svn.Props{
		"svn:author": []byte("alice"),
		"svn:date":   []byte("2026-09-05T16:48:12.273626Z"),
		"svn:log":    []byte("Implement zero-alloc hashfile header codec and pooling"),
	}
	var wire bytes.Buffer
	if err := Write(&wire, props); err != nil {
		b.Fatal(err)
	}
	encoded := wire.Bytes()
	b.Run("Read", func(b *testing.B) {
		b.ReportAllocs()
		var r bytes.Reader
		for b.Loop() {
			r.Reset(encoded)
			if _, err := Read(&r); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Write", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := Write(io.Discard, props); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func equalProps(first, second svn.Props) bool {
	if len(first) != len(second) {
		return false
	}
	for key, value := range first {
		if !bytes.Equal(value, second[key]) {
			return false
		}
	}
	return true
}
