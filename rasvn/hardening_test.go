package rasvn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestEncoderAndProtocolErrorNilGuards(t *testing.T) {
	t.Parallel()
	var nilEnc *Encoder
	var nilBuf *bytes.Buffer
	for _, tc := range []struct {
		name string
		enc  *Encoder
	}{
		{"nil_encoder", nilEnc},
		{"zero_encoder", &Encoder{}},
		{"nil_writer", NewEncoder(nil)},
		{"typed_nil_writer", NewEncoder(nilBuf)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := tc.enc.Encode(Number(1)); !errors.Is(err, svn.ErrIncorrectParams) {
				t.Fatalf("Encode = %v, want ErrIncorrectParams", err)
			}
			if err := tc.enc.Flush(); !errors.Is(err, svn.ErrIncorrectParams) {
				t.Fatalf("Flush = %v, want ErrIncorrectParams", err)
			}
			if err := tc.enc.WriteTuple("n", uint64(1)); !errors.Is(err, svn.ErrIncorrectParams) {
				t.Fatalf("WriteTuple = %v, want ErrIncorrectParams", err)
			}
		})
	}
	var nilProtoErr *ProtocolError
	if msg := nilProtoErr.Error(); msg == "" {
		t.Fatal("(*ProtocolError)(nil).Error() returned empty string")
	}
	if !errors.Is(nilProtoErr, svn.ErrRASvnMalformedData) {
		t.Fatalf("(*ProtocolError)(nil).Unwrap() = %v, want ErrRASvnMalformedData", nilProtoErr.Unwrap())
	}
}

func TestDecodeFailureCapsChainDepth(t *testing.T) {
	t.Parallel()
	t.Run("preserves_root_cause_and_signals_truncation", func(t *testing.T) {
		t.Parallel()
		items := make([]Item, maxFailureChainDepth+25)
		for i := range items {
			items[i] = List(Number(uint64(svn.ErrFSGeneral)), String([]byte("outer")), String(nil), Number(0))
		}
		items[len(items)-1] = List(Number(uint64(svn.ErrFSNotFound)), String([]byte("missing")), String(nil), Number(0))

		err := decodeFailure(items)
		if err == nil {
			t.Fatal("decodeFailure returned nil")
		}
		if !errors.Is(err, svn.ErrFSNotFound) {
			t.Fatalf("errors.Is(err, ErrFSNotFound) = false, err = %v", err)
		}
		if !errors.Is(err, svn.ErrRASvnMalformedData) {
			t.Fatalf("errors.Is(err, ErrRASvnMalformedData) = false, err = %v", err)
		}
		if !strings.Contains(err.Error(), "missing") {
			t.Fatalf("truncated error message %q omits retained root cause", err.Error())
		}
		depth := 0
		for cur := err; cur != nil; {
			depth++
			var se *svn.Error
			if !errors.As(cur, &se) {
				break
			}
			cur = se.Child
		}
		if depth != maxFailureChainDepth {
			t.Fatalf("failure chain depth = %d, want %d", depth, maxFailureChainDepth)
		}
	})

	t.Run("cmd_err_wrappers_before_root_cause", func(t *testing.T) {
		t.Parallel()
		items := make([]Item, maxFailureChainDepth+1)
		for i := range maxFailureChainDepth {
			items[i] = List(Number(uint64(svn.ErrRASvnCmdErr)), String([]byte("cmd")), String(nil), Number(0))
		}
		items[maxFailureChainDepth] = List(Number(uint64(svn.ErrFSNotFound)), String([]byte("missing")), String(nil), Number(0))

		err := decodeFailure(items)
		if !errors.Is(err, svn.ErrFSNotFound) {
			t.Fatalf("errors.Is(err, ErrFSNotFound) = false, err = %v", err)
		}
		if errors.Is(err, svn.ErrRASvnMalformedData) {
			t.Fatalf("unexpected truncation for single non-command error: %v", err)
		}
	})

	t.Run("cmd_err_wrappers_after_root_cause", func(t *testing.T) {
		t.Parallel()
		items := make([]Item, maxFailureChainDepth+1)
		items[0] = List(Number(uint64(svn.ErrFSNotFound)), String([]byte("missing")), String(nil), Number(0))
		for i := 1; i <= maxFailureChainDepth; i++ {
			items[i] = List(Number(uint64(svn.ErrRASvnCmdErr)), String([]byte("cmd")), String(nil), Number(0))
		}

		err := decodeFailure(items)
		if !errors.Is(err, svn.ErrFSNotFound) {
			t.Fatalf("errors.Is(err, ErrFSNotFound) = false, err = %v", err)
		}
		if errors.Is(err, svn.ErrRASvnMalformedData) {
			t.Fatalf("unexpected truncation for single non-command error: %v", err)
		}
	})

	t.Run("bounds_truncation_excerpts_and_preserves_full_child_messages", func(t *testing.T) {
		t.Parallel()
		largeOuter := strings.Repeat("é", maxFailureExcerptBytes*4)
		largeRoot := strings.Repeat("ö", maxFailureExcerptBytes*4)
		items := make([]Item, maxFailureChainDepth+10)
		for i := range items {
			items[i] = List(Number(uint64(svn.ErrFSGeneral)), String([]byte(largeOuter)), String(nil), Number(0))
		}
		items[len(items)-1] = List(Number(uint64(svn.ErrFSNotFound)), String([]byte(largeRoot)), String(nil), Number(0))

		err := decodeFailure(items)
		if !errors.Is(err, svn.ErrRASvnMalformedData) || !errors.Is(err, svn.ErrFSNotFound) {
			t.Fatalf("unexpected error flags: %v", err)
		}
		msg := err.Error()
		if !utf8.ValidString(msg) {
			t.Fatalf("truncated diagnostic is not valid UTF-8: %q", msg)
		}
		if maxAllowed := 2*maxFailureExcerptBytes + 128; len(msg) > maxAllowed {
			t.Fatalf("truncated diagnostic length = %d, want <= %d", len(msg), maxAllowed)
		}
		// Walk to the innermost retained error and confirm its full original message is intact.
		var leaf *svn.Error
		for cur := err; cur != nil; {
			var se *svn.Error
			if !errors.As(cur, &se) {
				break
			}
			leaf = se
			cur = se.Child
		}
		if leaf == nil {
			t.Fatal("missing leaf *svn.Error")
		}
		if leaf.Message != largeRoot {
			t.Fatalf("leaf root message length = %d, want %d", len(leaf.Message), len(largeRoot))
		}
	})
}

func TestTunnelNilCallbackStreamAndCRLFEnvResolution(t *testing.T) {
	t.Parallel()
	u, err := url.Parse("svn+custom://example.com/repo")
	if err != nil {
		t.Fatal(err)
	}
	var nilCtx context.Context
	for _, tc := range []struct {
		name   string
		stream io.ReadWriteCloser
	}{
		{"untyped_nil", nil},
		{"typed_nil", (*bufferStream)(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cb := &ra.Callbacks{
				Tunnel: func(context.Context, string, string, int, string) (io.ReadWriteCloser, error) {
					return tc.stream, nil
				},
			}
			if _, tunnelErr := tunnelConnection(nilCtx, u, cb); !errors.Is(tunnelErr, svn.ErrRACannotCreateTunnel) {
				t.Fatalf("tunnel stream (%s) = %v, want ErrRACannotCreateTunnel", tc.name, tunnelErr)
			}
		})
	}

	got, err := resolveTunnelCommand("$GOSVN_UNSET_TUNNEL_VAR_XYZ\r\n  ssh -q  ")
	if err != nil || got != "ssh -q" {
		t.Fatalf("resolveTunnelCommand(CRLF unset) = (%q, %v), want (\"ssh -q\", nil)", got, err)
	}
}

func TestResolveTunnelCommandCRLFEnvOverride(t *testing.T) {
	t.Setenv("GOSVN_CRLF_TUNNEL_VAR", "custom-ssh -i key")
	got, err := resolveTunnelCommand("$GOSVN_CRLF_TUNNEL_VAR\r\n  ssh -q  ")
	if err != nil || got != "custom-ssh -i key" {
		t.Fatalf("resolveTunnelCommand(CRLF set) = (%q, %v), want (\"custom-ssh -i key\", nil)", got, err)
	}
}

func TestConnectionCloseNilStreamAndEmptyListDecode(t *testing.T) {
	t.Parallel()
	conn := &connection{}
	if err := conn.Close(); err != nil {
		t.Fatalf("Close(nil stream) = %v, want nil", err)
	}
	item, err := NewDecoder(strings.NewReader("( ) ")).Decode()
	if err != nil || item.Kind != ListKind || item.List == nil || len(item.List) != 0 {
		t.Fatalf("Decode empty list = (%+v, %v), want non-nil empty List", item, err)
	}

	// Present empty list vs omitted optional list must remain distinguishable in ParseTuple.
	var present, omitted []Item
	if err = ParseTuple([]Item{item}, "l?l", &present, &omitted); err != nil {
		t.Fatalf("ParseTuple(l?l): %v", err)
	}
	if present == nil || len(present) != 0 {
		t.Fatalf("present list = %#v, want non-nil empty slice", present)
	}
	if omitted != nil {
		t.Fatalf("omitted list = %#v, want nil", omitted)
	}

	var buf bytes.Buffer
	enc := NewEncoder(&buf)
	if err = enc.WriteTuple("()"); err != nil {
		t.Fatalf("WriteTuple empty: %v", err)
	}
	if err = enc.Flush(); err != nil {
		t.Fatalf("Flush empty: %v", err)
	}
	if got := buf.String(); got != "( ( ) ) " {
		t.Fatalf("WriteTuple(\"()\") = %q, want %q", got, "( ( ) ) ")
	}
}

type typedNilContext struct{ context.Context }

func TestStreamCommandNilContext(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	var typedNilCtx context.Context = (*typedNilContext)(nil)

	t.Run("log", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{"untyped_nil", nilCtx},
			{"typed_nil", typedNilCtx},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				client, server := net.Pipe()
				defer func() { _ = client.Close() }()
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer func() { _ = server.Close() }()
					dec := NewDecoder(server)
					enc := NewEncoder(server)
					if _, err := dec.Decode(); err != nil {
						return
					}
					_ = enc.write(List(Word("success"), List(List(), String([]byte("realm")))))
					_ = enc.write(Word("done"))
					_ = enc.write(List(Word("success"), List()))
				}()

				session := &Session{conn: newConnection(client, nil, "", "", false)}
				if err := session.Log(tc.ctx, ra.LogOptions{}, nil); err != nil {
					t.Fatalf("Log(%s, ...) = %v, want nil", tc.name, err)
				}
				<-done
			})
		}
	})

	t.Run("get_file", func(t *testing.T) {
		t.Parallel()
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = server.Close() }()
			dec := NewDecoder(server)
			enc := NewEncoder(server)
			if _, err := dec.Decode(); err != nil {
				return
			}
			_ = enc.write(List(Word("success"), List(List(), String([]byte("realm")))))
			_ = enc.write(List(Word("success"), List(List(), Number(1), List())))
			_ = enc.write(String([]byte("hello")))
			_ = enc.write(String([]byte{}))
			_ = enc.write(List(Word("success"), List()))
		}()

		session := &Session{conn: newConnection(client, nil, "", "", false)}
		var dst bytes.Buffer
		rev, _, err := session.GetFile(nilCtx, "file.txt", 1, &dst, false)
		if err != nil {
			t.Fatalf("GetFile(nil, ...) = %v, want nil", err)
		}
		if rev != 1 || dst.String() != "hello" {
			t.Fatalf("GetFile(nil, ...) = (rev=%d, body=%q), want (1, \"hello\")", rev, dst.String())
		}
		<-done
	})
}

func TestReopenPlainSVNNilContext(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	repoURL := "svn://" + ln.Addr().String() + "/repo"
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 2 {
			srv, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			enc := NewEncoder(srv)
			dec := NewDecoder(srv)
			_ = enc.write(List(Word("success"), List(Number(2), Number(2), List(), List(Word("edit-pipeline")))))
			if _, decErr := dec.Decode(); decErr == nil {
				_ = enc.write(List(Word("success"), List(List(), String([]byte("realm")))))
				_ = enc.write(List(Word("success"), List(String([]byte("uuid-1")), String([]byte(repoURL)), List())))
			}
			_ = srv.Close()
		}
	}()

	var nilCtx context.Context
	var typedNilCtx context.Context = (*typedNilContext)(nil)
	session := &Session{url: repoURL, conn: &connection{callbacks: &ra.Callbacks{}}}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"untyped_nil", nilCtx},
		{"typed_nil", typedNilCtx},
	} {
		reopened, reopenErr := session.Reopen(tc.ctx)
		if reopenErr != nil {
			t.Fatalf("Reopen(%s) = %v, want nil", tc.name, reopenErr)
		}
		_ = reopened.Close()
	}
	<-done
}

func TestReportFinishAndAuthNilContext(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = server.Close() }()
		dec := NewDecoder(server)
		enc := NewEncoder(server)
		// update command -> request CRAM-MD5 password auth to exercise authenticate(nil).
		if _, err := dec.Decode(); err != nil {
			return
		}
		_ = enc.write(List(Word("success"), List(List(Word(saslMechCRAMMD5)), String([]byte("realm")))))
		if _, err := dec.Decode(); err != nil {
			return
		}
		_ = enc.write(List(Word("step"), List(String([]byte("<1.2@example.com>")))))
		if _, err := dec.Decode(); err != nil {
			return
		}
		_ = enc.write(List(Word("success"), List()))
		// finish-report -> empty auth -> close-edit -> final success.
		if _, err := dec.Decode(); err != nil {
			return
		}
		_ = enc.write(List(Word("success"), List(List(), String([]byte("realm")))))
		_ = enc.write(List(Word("close-edit"), List()))
		if _, err := dec.Decode(); err != nil {
			return
		}
		_ = enc.write(List(Word("success"), List()))
	}()

	session := &Session{conn: newConnection(client, nil, "alice", "secret", false)}
	rep, err := session.DoUpdate(nilCtx, 1, "", svn.DepthInfinity, false, false, delta.Noop())
	if err != nil {
		t.Fatalf("DoUpdate(nil, ...) = %v, want nil", err)
	}
	if err = rep.FinishReport(nilCtx); err != nil {
		t.Fatalf("FinishReport(nil) = %v, want nil", err)
	}
	<-done
}

type failingWriteStream struct {
	io.Reader
}

func (failingWriteStream) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (failingWriteStream) Close() error              { return nil }

func assertEncoderBufferZeroed(t *testing.T, enc *Encoder) {
	t.Helper()
	if n := enc.writer.Buffered(); n != 0 {
		t.Fatalf("encoder still has %d buffered bytes after scrub", n)
	}
	buf := enc.writer.AvailableBuffer()
	for i, b := range buf[:cap(buf)] {
		if b != 0 {
			t.Fatalf("encoder staging buffer retains non-zero byte 0x%02x at offset %d", b, i)
		}
	}
}

type partialThenRecoveringStream struct {
	written    bytes.Buffer
	writeCalls int
	closed     bool
}

func (*partialThenRecoveringStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *partialThenRecoveringStream) Write(p []byte) (int, error) {
	s.writeCalls++
	if s.writeCalls == 1 {
		n := min(len(p), 3)
		_, _ = s.written.Write(p[:n])
		return n, io.ErrShortWrite
	}
	_, _ = s.written.Write(p)
	return len(p), nil
}

func (s *partialThenRecoveringStream) Close() error {
	s.closed = true
	return nil
}

func TestSASLExchangeScrubsEncoderBuffer(t *testing.T) {
	t.Parallel()
	creds := &auth.Credentials{Kind: auth.Simple, Username: "alice", Password: "super-secret-password"}

	t.Run("plain_success", func(t *testing.T) {
		t.Parallel()
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = server.Close() }()
			dec := NewDecoder(server)
			enc := NewEncoder(server)
			if _, err := dec.Decode(); err != nil {
				return
			}
			_ = enc.write(List(Word("success"), List()))
		}()
		conn := newConnection(client, nil, creds.Username, creds.Password, false)
		if _, err := conn.exchangeCredentials(false, creds); err != nil {
			t.Fatalf("exchangeCredentials(PLAIN) = %v, want nil", err)
		}
		assertEncoderBufferZeroed(t, conn.writer)
		<-done
	})

	t.Run("cram_md5_success", func(t *testing.T) {
		t.Parallel()
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = server.Close() }()
			dec := NewDecoder(server)
			enc := NewEncoder(server)
			if _, err := dec.Decode(); err != nil {
				return
			}
			_ = enc.write(List(Word("step"), List(String([]byte("<challenge@example.com>")))))
			if _, err := dec.Decode(); err != nil {
				return
			}
			_ = enc.write(List(Word("success"), List()))
		}()
		conn := newConnection(client, nil, creds.Username, creds.Password, false)
		if _, err := conn.exchangeCredentials(true, creds); err != nil {
			t.Fatalf("exchangeCredentials(CRAM-MD5) = %v, want nil", err)
		}
		assertEncoderBufferZeroed(t, conn.writer)
		<-done
	})

	t.Run("plain_failed_write", func(t *testing.T) {
		t.Parallel()
		conn := newConnection(failingWriteStream{Reader: strings.NewReader("")}, nil, creds.Username, creds.Password, false)
		if _, err := conn.exchangeCredentials(false, creds); err == nil {
			t.Fatal("exchangeCredentials(PLAIN, failing writer) = nil, want error")
		}
		assertEncoderBufferZeroed(t, conn.writer)
	})

	t.Run("partial_write_closes_stream_before_reuse", func(t *testing.T) {
		t.Parallel()
		stream := &partialThenRecoveringStream{}
		conn := newConnection(stream, nil, creds.Username, creds.Password, false)
		retry, err := conn.exchangeCredentials(false, creds)
		if retry || !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("exchangeCredentials(partial write) = (retry=%t, err=%v), want (false, ErrShortWrite)", retry, err)
		}
		assertEncoderBufferZeroed(t, conn.writer)
		if !stream.closed {
			t.Fatal("stream was not closed after partial SASL write failure")
		}
		// Even though the underlying writer would succeed on a second Write,
		// subsequent commands must fail with ErrRASvnConnectionClosed instead
		// of appending to the incomplete authentication frame.
		if _, cmdErr := conn.command(t.Context(), "get-latest-rev"); !errors.Is(cmdErr, svn.ErrRASvnConnectionClosed) {
			t.Fatalf("subsequent command after partial SASL write = %v, want ErrRASvnConnectionClosed", cmdErr)
		}
		if stream.writeCalls != 1 {
			t.Fatalf("stream.writeCalls = %d, want 1 (no bytes appended after partial write)", stream.writeCalls)
		}
	})
}

type repeatingFailureReader struct {
	prefix  []byte
	entry   []byte
	pos     int
	written int64
	closed  bool
}

func (r *repeatingFailureReader) Read(p []byte) (int, error) {
	n := 0
	if len(r.prefix) > 0 {
		copied := copy(p, r.prefix)
		r.prefix = r.prefix[copied:]
		n += copied
	}
	for n < len(p) {
		copied := copy(p[n:], r.entry[r.pos:])
		r.pos = (r.pos + copied) % len(r.entry)
		n += copied
	}
	r.written += int64(n)
	return n, nil
}

func (r *repeatingFailureReader) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (r *repeatingFailureReader) Close() error {
	r.closed = true
	return nil
}

func TestReadResponseBoundsFailureDecode(t *testing.T) {
	t.Parallel()
	t.Run("aborts_flood_and_closes_stream", func(t *testing.T) {
		t.Parallel()
		stream := &repeatingFailureReader{
			prefix: []byte("( failure ( "),
			entry:  []byte("( 160013 1:e 0: 0 ) "),
		}
		conn := newConnection(stream, nil, "", "", false)
		_, err := conn.readResponse()
		if !errors.Is(err, svn.ErrRASvnMalformedData) {
			t.Fatalf("readResponse(flooded failure) = %v, want ErrRASvnMalformedData", err)
		}
		// Decoder must abort well before reading anywhere near maxClientResponseBytes.
		if stream.written > 64<<10 {
			t.Fatalf("readResponse read %d bytes from flooded failure stream, want <= 64 KiB", stream.written)
		}
		if !stream.closed {
			t.Fatal("stream was not closed after failure-budget decode abort")
		}
		if _, cmdErr := conn.command(t.Context(), "get-latest-rev"); !errors.Is(cmdErr, svn.ErrRASvnConnectionClosed) {
			t.Fatalf("subsequent command after decode abort = %v, want ErrRASvnConnectionClosed", cmdErr)
		}
	})

	t.Run("allows_large_hook_diagnostic", func(t *testing.T) {
		t.Parallel()
		hookMsg := bytes.Repeat([]byte("h"), 2<<20)
		var wire bytes.Buffer
		enc := NewEncoder(&wire)
		if err := enc.write(List(
			Word(wireStatusFailure),
			List(List(Number(uint64(svn.ErrReposHookFailure)), String(hookMsg), String(nil), Number(0))),
		)); err != nil {
			t.Fatal(err)
		}
		conn := newConnection(&bufferStream{&wire}, nil, "", "", false)
		_, err := conn.readResponse()
		if !errors.Is(err, svn.ErrReposHookFailure) {
			t.Fatalf("readResponse(2 MiB hook failure) = %v, want ErrReposHookFailure", err)
		}
	})
}

func TestReadLockResultsBudgetsAndCloseOnError(t *testing.T) {
	t.Parallel()
	t.Run("large_success_comment_passes", func(t *testing.T) {
		t.Parallel()
		comment := bytes.Repeat([]byte("c"), 2<<20)
		var wire bytes.Buffer
		enc := NewEncoder(&wire)
		lockTuple := List(
			String([]byte("file.txt")),
			String([]byte("opaquelocktoken:1")),
			String([]byte("alice")),
			List(String(comment)),
			String([]byte("2026-01-01T00:00:00.000000Z")),
			List(),
		)
		if err := enc.write(List(Word(wireStatusSuccess), lockTuple)); err != nil {
			t.Fatal(err)
		}
		if err := enc.write(Word("done")); err != nil {
			t.Fatal(err)
		}
		conn := newConnection(&bufferStream{&wire}, nil, "", "", false)
		results, err := conn.readLockResults("lock-many", []string{"file.txt"})
		if err != nil {
			t.Fatalf("readLockResults(2 MiB comment) = %v, want nil", err)
		}
		if len(results) != 1 || results[0].err != nil || results[0].lock == nil || len(results[0].lock.Comment) != len(comment) {
			t.Fatalf("unexpected lock result: %+v", results)
		}
	})

	t.Run("flooded_failure_aborts_and_closes_stream", func(t *testing.T) {
		t.Parallel()
		stream := &repeatingFailureReader{
			prefix: []byte("( failure ( "),
			entry:  []byte("( 160013 1:e 0: 0 ) "),
		}
		conn := newConnection(stream, nil, "", "", false)
		_, err := conn.readLockResults("lock-many", []string{"file.txt"})
		if !errors.Is(err, svn.ErrRASvnMalformedData) {
			t.Fatalf("readLockResults(flooded failure) = %v, want ErrRASvnMalformedData", err)
		}
		if !stream.closed {
			t.Fatal("stream was not closed after lock failure-budget decode abort")
		}
		if _, cmdErr := conn.command(t.Context(), "get-latest-rev"); !errors.Is(cmdErr, svn.ErrRASvnConnectionClosed) {
			t.Fatalf("subsequent command after lock decode abort = %v, want ErrRASvnConnectionClosed", cmdErr)
		}
	})

	t.Run("unknown_status_closes_stream", func(t *testing.T) {
		t.Parallel()
		wire := bytes.NewBufferString("( bogus ( ) ) done ( success ( ) ) ")
		conn := newConnection(&bufferStream{wire}, nil, "", "", false)
		_, err := conn.readLockResults("lock-many", []string{"file.txt"})
		if !errors.Is(err, svn.ErrRASvnMalformedData) {
			t.Fatalf("readLockResults(unknown status) = %v, want ErrRASvnMalformedData", err)
		}
		if _, cmdErr := conn.command(t.Context(), "get-latest-rev"); !errors.Is(cmdErr, svn.ErrRASvnConnectionClosed) {
			t.Fatalf("subsequent command after unknown lock status = %v, want ErrRASvnConnectionClosed", cmdErr)
		}
	})
}

func TestSASLErrorPathsCloseStream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply string
		want  svn.Code
	}{
		{
			name:  "no_supported_mechanism",
			reply: "( success ( ( DIGEST-MD5 ) 5:realm ) ) ",
			want:  svn.ErrRASvnNoMechanisms,
		},
		{
			name:  "anonymous_rejected",
			reply: "( success ( ( ANONYMOUS ) 5:realm ) ) ( failure ( 6:denied ) ) ",
			want:  svn.ErrRANotAuthorized,
		},
		{
			name:  "credentials_exhausted",
			reply: "( success ( ( CRAM-MD5 ) 5:realm ) ) ",
			want:  svn.ErrRANotAuthorized,
		},
		{
			name:  "malformed_auth_request",
			reply: "( success ( 1 ) ) ",
			want:  svn.ErrRASvnMalformedData,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wire := bytes.NewBufferString(tc.reply)
			conn := newConnection(&bufferStream{wire}, nil, "", "", false)
			if err := conn.authenticate(t.Context()); !errors.Is(err, tc.want) {
				t.Fatalf("authenticate(%s) = %v, want %v", tc.name, err, tc.want)
			}
			if _, cmdErr := conn.command(t.Context(), "get-latest-rev"); !errors.Is(cmdErr, svn.ErrRASvnConnectionClosed) {
				t.Fatalf("subsequent command after %s = %v, want ErrRASvnConnectionClosed", tc.name, cmdErr)
			}
		})
	}
}
