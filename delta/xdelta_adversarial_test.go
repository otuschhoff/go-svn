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

	// 2. Saturate the rolling-hash buckets for the first 3 offsets of
	// target = prefix + anchorBlock with non-matching decoy blocks so those
	// positions miss during forward scanning and accumulate as pending literals.
	// When anchorBlock matches at target offset len(prefix), backward match
	// extension (xdelta.c:309-315) must walk back across all 3 pending prefix
	// bytes and emit a single OpSource with 0 literal bytes.
	bucketOf := func(block []byte) uint32 {
		return (rollingHash(block) * xdeltaHashMultiplier) >> xdeltaHashShift
	}
	findDecoy := func(wantBucket uint32, avoid []byte) []byte {
		cand := make([]byte, xdeltaBlockSize)
		for i := range cand {
			cand[i] = byte(0x80 + (i % 61))
		}
		for n := uint32(0); ; n++ {
			cand[0] = byte(n)
			cand[1] = byte(n >> 8)
			cand[2] = byte(n >> 16)
			cand[3] = byte(n >> 24)
			if bucketOf(cand) == wantBucket && !bytes.Equal(cand, avoid) {
				return cand
			}
		}
	}

	prefix := []byte("XYZ")
	anchorBlock := make([]byte, xdeltaBlockSize)
	for i := range anchorBlock {
		anchorBlock[i] = byte(i + 1)
	}
	dst := append(append([]byte(nil), prefix...), anchorBlock...)
	anchorBucket := bucketOf(anchorBlock)

	var src bytes.Buffer
	for k := range len(prefix) {
		winBlock := dst[k : k+xdeltaBlockSize]
		b := bucketOf(winBlock)
		if b == anchorBucket {
			t.Fatalf("unexpected bucket collision between prefix[%d] and anchorBlock", k)
		}
		decoy := findDecoy(b, winBlock)
		for range xdeltaMaxBucketChain {
			src.Write(decoy)
			src.WriteByte(0)
		}
	}
	wantStart := src.Len()
	src.Write(dst)
	src.WriteString("END-NO-TRAILER-MATCH")

	win := buildWindow(src.Bytes(), dst, 0)
	rebuilt, err := ApplyWindow(src.Bytes(), win)
	if err != nil || !bytes.Equal(rebuilt, dst) {
		t.Fatalf("ApplyWindow = (%v, match=%v)", err, bytes.Equal(rebuilt, dst))
	}
	if len(win.Ops) != 1 || win.Ops[0] != (Op{Kind: OpSource, Offset: wantStart, Length: len(dst)}) || len(win.NewData) != 0 {
		t.Fatalf("backward-extended window = (ops=%+v, newData=%d), want single OpSource at %d len %d", win.Ops, len(win.NewData), wantStart, len(dst))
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
