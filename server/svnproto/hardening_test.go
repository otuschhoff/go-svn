package svnproto

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

func TestServerNilGuards(t *testing.T) {
	t.Parallel()
	var nilSrv *Server
	var nilCtx context.Context

	if err := nilSrv.Serve(nil); !errors.Is(err, errNilServer) {
		t.Fatalf("nil.Serve(nil) = %v, want errNilServer", err)
	}
	if err := (&Server{}).Serve(nil); !errors.Is(err, errNilListener) {
		t.Fatalf("Serve(nil) = %v, want errNilListener", err)
	}
	if err := nilSrv.ServeConn(t.Context(), &bytes.Buffer{}, ""); !errors.Is(err, errNilServer) {
		t.Fatalf("nil.ServeConn = %v, want errNilServer", err)
	}
	if err := (&Server{}).ServeConn(t.Context(), nil, ""); !errors.Is(err, errNilStream) {
		t.Fatalf("ServeConn(nil rw) = %v, want errNilStream", err)
	}
	if err := nilSrv.Shutdown(t.Context()); !errors.Is(err, errNilServer) {
		t.Fatalf("nil.Shutdown = %v, want errNilServer", err)
	}
	if err := (&Server{}).Shutdown(nilCtx); err != nil {
		t.Fatalf("Shutdown(nil ctx) = %v, want nil", err)
	}
	// ServeConn with nil ctx must not panic (EOF ends handshake cleanly).
	_ = (&Server{}).ServeConn(nilCtx, &bytes.Buffer{}, "")
}

func TestServerCompressionClamping(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   *int
		want int
	}{
		{"nil_defaults_to_5", nil, defaultCompressionLevel},
		{"negative_clamps_to_0", new(-3), minCompressionLevel},
		{"zero_preserved", new(0), 0},
		{"valid_mid", new(6), 6},
		{"oversized_clamps_to_9", new(42), maxCompressionLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &Server{Compression: tc.in}
			c := s.newConnection(t.Context(), &bytes.Buffer{}, "")
			if c.compression != tc.want {
				t.Fatalf("compression = %d, want %d", c.compression, tc.want)
			}
		})
	}
}

func TestFailureChainDepthLimitAndCodeSanitization(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	c := &connection{output: &out, ctx: t.Context()}
	c.writer = rasvn.NewWriter(c)

	// Construct a deep error chain exceeding maxErrorChainDepth with a cyclic tail.
	head := &svn.Error{Code: svn.ErrFSGeneral, Message: "root"}
	cur := head
	for range maxErrorChainDepth + 10 {
		next := &svn.Error{Code: svn.ErrFSGeneral, Message: "child"}
		cur.Child = next
		cur = next
	}
	cur.Child = head // cycle

	if err := c.failure(head); err != nil {
		t.Fatalf("failure(deep/cyclic): %v", err)
	}
	decoded, err := rasvn.NewReader(&out).Decode()
	if err != nil {
		t.Fatalf("decode failure reply: %v", err)
	}
	if len(decoded.List) != 2 || decoded.List[0].Word != wireFailure {
		t.Fatalf("unexpected reply: %+v", decoded)
	}
	if got := len(decoded.List[1].List); got != maxErrorChainDepth {
		t.Fatalf("failure chain length = %d, want %d", got, maxErrorChainDepth)
	}

	// Non-positive SVN error code must normalize to ErrFSGeneral (positive).
	out.Reset()
	if err = c.failure(&svn.Error{Code: -7, Message: "bad"}); err != nil {
		t.Fatalf("failure(negative code): %v", err)
	}
	decoded, err = rasvn.NewReader(&out).Decode()
	if err != nil {
		t.Fatal(err)
	}
	if got := decoded.List[1].List[0].List[0].Number; got != uint64(svn.ErrFSGeneral) {
		t.Fatalf("normalized code = %d, want %d", got, svn.ErrFSGeneral)
	}
}

func TestReadCommandItemLimit(t *testing.T) {
	t.Parallel()
	// Craft a command tuple with > maxCommandItems tiny empty lists to ensure
	// DecodeLimited rejects item-count DoS even when MaxRequestSize == 0.
	var payload strings.Builder
	payload.WriteString("( log ( ")
	for range maxCommandItems + 2 {
		payload.WriteString("() ")
	}
	payload.WriteString(") ) ")

	c := &connection{reader: rasvn.NewLimitedReader(strings.NewReader(payload.String()), 0)}
	if _, _, err := c.readCommand(); err == nil {
		t.Fatal("readCommand accepted tuple exceeding maxCommandItems")
	}
}

func TestNilEntryAndLockFormatters(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	c := &connection{output: &out}
	c.writer = rasvn.NewWriter(c)

	if err := c.sendListEntry("a", nil, svn.DirentAll); err != nil {
		t.Fatalf("sendListEntry(nil) = %v, want nil", err)
	}
	if item := lockItem(nil); item.Kind != rasvn.ListKind || len(item.List) != 0 {
		t.Fatalf("lockItem(nil) = %+v, want empty list", item)
	}
	if items := propItems(nil); items != nil {
		t.Fatalf("propItems(nil) = %+v, want nil", items)
	}
}

func TestFileChunksPoolAndCtxCancel(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	c := &connection{output: &out}
	c.writer = rasvn.NewWriter(c)

	// Streaming across multiple 4 KiB chunks succeeds and flushes exact chunk boundaries.
	buf := acquireFileChunk()
	defer releaseFileChunk(buf)
	fc := fileChunks{writer: c.writer, buf: buf, ctxErr: t.Context().Err}
	data := bytes.Repeat([]byte("a"), fileChunkSize*2+17)
	n, err := fc.Write(data)
	if err != nil || n != len(data) || fc.used != 17 {
		t.Fatalf("Write = (%d, %v) used=%d, want (%d, nil) used=17", n, err, fc.used, len(data))
	}

	// Canceled context aborts mid-stream without encoding further chunks.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	fcCanceled := fileChunks{writer: c.writer, buf: buf, ctxErr: canceled.Err}
	if _, err = fcCanceled.Write(data); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Write = %v, want context.Canceled", err)
	}
}

func TestFoldUsernameConformity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		user, mode, want string
	}{
		{"Alice", "", "Alice"},
		{"alice", "lower", "alice"},
		{"ALICE", "upper", "ALICE"},
		{"AlIcE-42", "lower", "alice-42"},
		{"AlIcE-42", "upper", "ALICE-42"},
		// APR convert_case is byte-wise ASCII; non-ASCII bytes remain unchanged.
		{"Älice", "lower", "Älice"},
		{"älice", "upper", "äLICE"},
	}
	for _, tc := range cases {
		if got := foldUsername(tc.user, tc.mode); got != tc.want {
			t.Errorf("foldUsername(%q, %q) = %q, want %q", tc.user, tc.mode, got, tc.want)
		}
	}
}
