package delta

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestTxDeltaStreamRoundTrip(t *testing.T) {
	source := bytes.Repeat([]byte("0123456789abcdef"), 20000)
	target := append([]byte(nil), source...)
	copy(target[70000:], bytes.Repeat([]byte("changed!"), 1000))
	target = append(target, []byte("tail")...)
	stream := NewTxDeltaStream(bytes.NewReader(source), bytes.NewReader(target))
	var windows []Window
	for {
		window, err := stream.NextWindow()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if window.TargetLength > MaxWindowSize {
			t.Fatalf("target window size = %d", window.TargetLength)
		}
		windows = append(windows, *window)
	}
	var reconstructed bytes.Buffer
	checksum, err := Apply(bytes.NewReader(source), &reconstructed, Windows(windows...), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reconstructed.Bytes(), target) {
		t.Fatal("reconstructed target differs")
	}
	if got := stream.(*TxDeltaStream).MD5(); got == nil || !got.Equal(checksum) {
		t.Fatalf("stream checksum = %v, apply checksum = %v", got, checksum)
	}
}

func TestWindowOwnership(t *testing.T) {
	first := bytes.Repeat([]byte("x"), MaxWindowSize)
	stream := NewTxDeltaStream(nil, io.MultiReader(bytes.NewReader(first), bytes.NewReader(bytes.Repeat([]byte("y"), MaxWindowSize))))
	w, err := stream.NextWindow()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.NextWindow(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(w.NewData, first) {
		t.Fatal("next window overwrote returned literals")
	}
}

func TestTxDeltaRandomProperty(t *testing.T) {
	stream := rand.NewChaCha8([32]byte{1})
	random := rand.New(stream) //nolint:gosec // deterministic PRNG for unit test
	for iteration := range 200 {
		source := make([]byte, random.IntN(8192))
		target := make([]byte, random.IntN(8192))
		_, _ = stream.Read(source)
		_, _ = stream.Read(target)
		if iteration%2 == 0 && len(source) > 128 && len(target) > 128 {
			copy(target[32:], source[64:])
		}
		stream := NewTxDeltaStream(bytes.NewReader(source), bytes.NewReader(target))
		var reconstructed bytes.Buffer
		if _, err := Apply(bytes.NewReader(source), &reconstructed, stream, nil); err != nil {
			t.Fatalf("iteration %d: %v", iteration, err)
		}
		if !bytes.Equal(reconstructed.Bytes(), target) {
			t.Fatalf("iteration %d differs", iteration)
		}
	}
}

func TestRollingHashUpdateMatchesRecomputation(t *testing.T) {
	data := make([]byte, xdeltaBlockSize*4)
	random := rand.NewChaCha8([32]byte{2})
	_, _ = random.Read(data)
	hash := rollingHash(data[:xdeltaBlockSize])
	for position := 1; position+xdeltaBlockSize <= len(data); position++ {
		hash = rollHash(hash, data[position-1], data[position+xdeltaBlockSize-1])
		if want := rollingHash(data[position : position+xdeltaBlockSize]); hash != want {
			t.Fatalf("position %d: rolling hash %08x, recomputed %08x", position, hash, want)
		}
	}
}

func TestTxDeltaCompressionRatio(t *testing.T) {
	baselines, err := os.Open("../testdata/delta/sizes.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer baselines.Close()
	scanner := bufio.NewScanner(baselines)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) != 2 {
			t.Fatalf("invalid sizes line %q", scanner.Text())
		}
		referenceSize, err := strconv.Atoi(fields[1])
		if err != nil {
			t.Fatal(err)
		}
		t.Run(fields[0], func(t *testing.T) {
			source, err := os.ReadFile("../testdata/delta/" + fields[0] + ".a")
			if err != nil {
				t.Fatal(err)
			}
			target, err := os.ReadFile("../testdata/delta/" + fields[0] + ".b")
			if err != nil {
				t.Fatal(err)
			}
			var encoded bytes.Buffer
			encoder, err := NewEncoder(&encoded, 0)
			if err != nil {
				t.Fatal(err)
			}
			stream := NewTxDeltaStream(bytes.NewReader(source), bytes.NewReader(target))
			for {
				window, streamErr := stream.NextWindow()
				if errors.Is(streamErr, io.EOF) {
					break
				}
				if streamErr != nil {
					t.Fatal(streamErr)
				}
				if writeWindowErr := encoder.WriteWindow(*window); writeWindowErr != nil {
					t.Fatal(writeWindowErr)
				}
			}
			if closeErr := encoder.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if encoded.Len() > referenceSize*120/100 {
				t.Fatalf("encoded size %d exceeds 120%% of reference size %d", encoded.Len(), referenceSize)
			}
			decoder, err := NewDecoder(bytes.NewReader(encoded.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			var reconstructed bytes.Buffer
			if _, err := Apply(bytes.NewReader(source), &reconstructed, decoder, nil); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(reconstructed.Bytes(), target) {
				t.Fatal("reconstructed fixture differs")
			}
		})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestSendContents(t *testing.T) {
	var windows []Window
	closed := false
	handler := &recordingWindowHandler{windows: &windows, closed: &closed}
	checksum, err := SendContents([]byte("contents"), handler)
	if err != nil || !closed || !checksum.Equal(svn.Sum(svn.ChecksumMD5, []byte("contents"))) {
		t.Fatalf("SendContents = %s, closed %v, error %v", checksum.Hex(), closed, err)
	}
}

func TestNilGuardsAndZeroProgressReader(t *testing.T) {
	if _, err := NewEncoder(nil, 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("NewEncoder(nil) = %v, want ErrIncorrectParams", err)
	}
	if _, err := SendStream(nil, bytes.NewReader([]byte("x")), nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("SendStream(nil handler) = %v, want ErrIncorrectParams", err)
	}
	var nilHandlerFn WindowHandlerFunc
	if err := nilHandlerFn.Window(&Window{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil WindowHandlerFunc.Window = %v, want ErrIncorrectParams", err)
	}
	if err := nilHandlerFn.Close(); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil WindowHandlerFunc.Close = %v, want ErrIncorrectParams", err)
	}
	if _, err := SendStream(nil, nil, nilHandlerFn); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("SendStream(typed-nil WindowHandlerFunc) = %v, want ErrIncorrectParams", err)
	}
	if _, err := SendString("a", "b", nilHandlerFn); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("SendString(typed-nil WindowHandlerFunc) = %v, want ErrIncorrectParams", err)
	}
	if _, err := SendContents([]byte("x"), nilHandlerFn); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("SendContents(typed-nil WindowHandlerFunc) = %v, want ErrIncorrectParams", err)
	}
	if _, err := SendContents(nil, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("SendContents(nil) = %v, want ErrIncorrectParams", err)
	}
	stream := NewTxDeltaStream(nil, zeroProgressReader{})
	if _, err := stream.NextWindow(); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("zero-progress NextWindow = %v, want io.ErrNoProgress", err)
	}

	// SendContents: empty input emits 0 windows and still closes handler;
	// multi-window input splits at MaxWindowSize and isolates NewData from
	// subsequent caller mutations.
	var emptyWins []Window
	emptyClosed := false
	emptySum, err := SendContents(nil, &recordingWindowHandler{windows: &emptyWins, closed: &emptyClosed})
	if err != nil || !emptyClosed || len(emptyWins) != 0 || !emptySum.Equal(svn.EmptyMD5) {
		t.Fatalf("SendContents(nil) = (%s, wins=%d, closed=%v, err=%v)", emptySum.Hex(), len(emptyWins), emptyClosed, err)
	}

	multi := bytes.Repeat([]byte("M"), MaxWindowSize*2+17)
	expectedMulti := bytes.Clone(multi)
	var multiWins []Window
	multiClosed := false
	multiSum, err := SendContents(multi, &recordingWindowHandler{windows: &multiWins, closed: &multiClosed})
	if err != nil || !multiClosed || len(multiWins) != 3 {
		t.Fatalf("SendContents(multi) = (wins=%d, closed=%v, err=%v), want 3 windows", len(multiWins), multiClosed, err)
	}
	clear(multi) // mutate caller slice after SendContents
	var rebuilt bytes.Buffer
	appliedSum, err := Apply(nil, &rebuilt, Windows(multiWins...), &multiSum)
	if err != nil || !appliedSum.Equal(multiSum) || !bytes.Equal(rebuilt.Bytes(), expectedMulti) {
		t.Fatalf("rebuilt multi mismatch: err=%v, len=%d", err, rebuilt.Len())
	}
}

type zeroProgressReader struct{}

func (zeroProgressReader) Read([]byte) (int, error) { return 0, nil }

func FuzzTxDeltaRoundTrip(f *testing.F) {
	f.Add([]byte("source contents"), []byte("source changed contents"))
	f.Add([]byte(nil), []byte("new file"))
	f.Fuzz(func(t *testing.T, source, target []byte) {
		if len(source) > MaxWindowSize*2 || len(target) > MaxWindowSize*2 {
			t.Skip()
		}
		stream := NewTxDeltaStream(bytes.NewReader(source), bytes.NewReader(target))
		var reconstructed bytes.Buffer
		if _, err := Apply(bytes.NewReader(source), &reconstructed, stream, nil); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(reconstructed.Bytes(), target) {
			t.Fatal("reconstructed target differs")
		}
	})
}

type recordingWindowHandler struct {
	windows *[]Window
	closed  *bool
}

func (handler *recordingWindowHandler) Window(window *Window) error {
	*handler.windows = append(*handler.windows, *window)
	return nil
}

func (handler *recordingWindowHandler) Close() error {
	*handler.closed = true
	return nil
}
