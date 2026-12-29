package delta

import (
	"bytes"
	"testing"
)

func TestUnchangedShortFinalWindow(t *testing.T) {
	data := []byte("unchanged tail")
	w := buildWindow(data, data, MaxWindowSize)
	if len(w.NewData) != 0 || len(w.Ops) != 1 || w.Ops[0].Kind != OpSource {
		t.Fatalf("expected source copy, got %+v", w)
	}
}

func TestBuildWindowWithRepeatedSource(t *testing.T) {
	source := bytes.Repeat([]byte("a"), MaxWindowSize)
	target := append(bytes.Repeat([]byte("a"), MaxWindowSize/2), bytes.Repeat([]byte("b"), MaxWindowSize/2)...)
	window := buildWindow(source, target, 0)
	actual, err := ApplyWindow(source, window)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, target) {
		t.Fatal("generated window did not reproduce repeated target")
	}
	if len(window.Ops) > 3 {
		t.Fatalf("generated %d operations for repeated input", len(window.Ops))
	}
}

func TestXdeltaBackwardExtensionEmptyTargetAndOpCoalescing(t *testing.T) {
	t.Parallel()

	// 1. Empty target produces an empty valid window with preserved SourceOffset.
	empty := buildWindow([]byte("source-bytes"), nil, 99)
	if empty.SourceOffset != 99 || empty.SourceLength != 12 || empty.TargetLength != 0 || len(empty.Ops) != 0 || len(empty.NewData) != 0 {
		t.Fatalf("empty target window = %+v", empty)
	}
	if err := empty.Validate(); err != nil {
		t.Fatalf("empty.Validate(): %v", err)
	}

	// 2. Saturate one rolling-hash bucket past xdeltaMaxBucketChain (256) with
	// identical 64-byte blocks so a later occurrence of that same 64-byte block
	// is dropped from the bucket, followed immediately by a unique 64-byte
	// anchor block. Backward match extension (xdelta.c:309-315) must walk back
	// from the unique anchor across the unindexed prefix and coalesce into a
	// single OpSource with 0 literal bytes.
	repeatedBlock := bytes.Repeat([]byte("R"), xdeltaBlockSize)
	anchorBlock := make([]byte, xdeltaBlockSize)
	for i := range anchorBlock {
		anchorBlock[i] = byte(i + 1)
	}
	var src bytes.Buffer
	for range xdeltaMaxBucketChain + 8 {
		src.Write(repeatedBlock)
		src.WriteByte(0xff) // break contiguous run so early copies cannot extend into anchor
	}
	prefix := []byte("UNALIGNED-PREFIX-")
	wantStart := src.Len()
	src.Write(prefix)
	src.Write(repeatedBlock)
	src.Write(anchorBlock)

	var dst bytes.Buffer
	dst.Write(prefix)
	dst.Write(repeatedBlock)
	dst.Write(anchorBlock)

	win := buildWindow(src.Bytes(), dst.Bytes(), 0)
	rebuilt, err := ApplyWindow(src.Bytes(), win)
	if err != nil || !bytes.Equal(rebuilt, dst.Bytes()) {
		t.Fatalf("ApplyWindow = (%v, match=%v)", err, bytes.Equal(rebuilt, dst.Bytes()))
	}
	if len(win.Ops) != 1 || win.Ops[0] != (Op{Kind: OpSource, Offset: wantStart, Length: dst.Len()}) || len(win.NewData) != 0 {
		t.Fatalf("backward-extended window = (ops=%+v, newData=%d), want single OpSource at %d len %d", win.Ops, len(win.NewData), wantStart, dst.Len())
	}

	// 3. Contiguous OpSource and OpNew operations coalesce in place.
	var coalesced Window
	appendSourceOp(&coalesced, 10, 5)
	appendSourceOp(&coalesced, 15, 7)
	appendSourceOp(&coalesced, 30, 4) // non-contiguous: stays separate
	appendLiteral(&coalesced, []byte("ab"))
	appendLiteral(&coalesced, []byte("cde"))
	if len(coalesced.Ops) != 3 ||
		coalesced.Ops[0] != (Op{Kind: OpSource, Offset: 10, Length: 12}) ||
		coalesced.Ops[1] != (Op{Kind: OpSource, Offset: 30, Length: 4}) ||
		coalesced.Ops[2] != (Op{Kind: OpNew, Offset: 0, Length: 5}) ||
		string(coalesced.NewData) != "abcde" {
		t.Fatalf("coalesced ops = %+v, newData = %q", coalesced.Ops, coalesced.NewData)
	}
}
