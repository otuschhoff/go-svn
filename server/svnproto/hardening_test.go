package svnproto

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

type closeTrackingStream struct {
	bytes.Buffer
	closed bool
}

func (s *closeTrackingStream) Close() error {
	s.closed = true
	return nil
}

type closeTrackingListener struct {
	closed bool
}

func (*closeTrackingListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l *closeTrackingListener) Close() error            { l.closed = true; return nil }
func (*closeTrackingListener) Addr() net.Addr            { return &net.TCPAddr{} }

type cyclicNonSVNError struct {
	next error
}

func (*cyclicNonSVNError) Error() string   { return "cyclic wrapper" }
func (e *cyclicNonSVNError) Unwrap() error { return e.next }

type wideMultiError struct {
	children []error
}

func (*wideMultiError) Error() string     { return "wide multi error" }
func (e *wideMultiError) Unwrap() []error { return e.children }

// panicOnNilContext implements context.Context and dereferences its receiver so
// any call on a typed-nil *panicOnNilContext panics immediately.
type panicOnNilContext struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context rejection
}

func (c *panicOnNilContext) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *panicOnNilContext) Done() <-chan struct{}       { return c.parent.Done() }
func (c *panicOnNilContext) Err() error                  { return c.parent.Err() }
func (c *panicOnNilContext) Value(key any) any           { return c.parent.Value(key) }

func TestServerNilGuards(t *testing.T) {
	t.Parallel()
	var nilSrv *Server
	var nilCtx context.Context

	if err := nilSrv.Serve(nil); !errors.Is(err, errNilServer) {
		t.Fatalf("nil.Serve(nil) = %v, want errNilServer", err)
	}
	// nil.Serve must still close a supplied listener before returning errNilServer.
	ln := &closeTrackingListener{}
	if err := nilSrv.Serve(ln); !errors.Is(err, errNilServer) || !ln.closed {
		t.Fatalf("nil.Serve(ln) = %v (closed=%v), want errNilServer and closed=true", err, ln.closed)
	}
	if err := (&Server{}).Serve(nil); !errors.Is(err, errNilListener) {
		t.Fatalf("Serve(nil) = %v, want errNilListener", err)
	}
	var typedNilListener *net.TCPListener
	if err := (&Server{}).Serve(typedNilListener); !errors.Is(err, errNilListener) {
		t.Fatalf("Serve(typedNilListener) = %v, want errNilListener", err)
	}
	// nil.ServeConn must close a supplied io.Closer stream before returning errNilServer.
	stream := &closeTrackingStream{}
	if err := nilSrv.ServeConn(t.Context(), stream, ""); !errors.Is(err, errNilServer) || !stream.closed {
		t.Fatalf("nil.ServeConn(stream) = %v (closed=%v), want errNilServer and closed=true", err, stream.closed)
	}
	if err := (&Server{}).ServeConn(t.Context(), nil, ""); !errors.Is(err, errNilStream) {
		t.Fatalf("ServeConn(nil rw) = %v, want errNilStream", err)
	}
	// Typed-nil net.Conn with Logger configured must be rejected without panicking in RemoteAddr.
	var typedNilConn *net.TCPConn
	loggedSrv := &Server{Logger: slog.New(slog.DiscardHandler)}
	if err := loggedSrv.ServeConn(t.Context(), typedNilConn, ""); !errors.Is(err, errNilStream) {
		t.Fatalf("ServeConn(typedNilConn) = %v, want errNilStream", err)
	}
	if err := nilSrv.Shutdown(t.Context()); !errors.Is(err, errNilServer) {
		t.Fatalf("nil.Shutdown = %v, want errNilServer", err)
	}
	if err := (&Server{}).Shutdown(nilCtx); err != nil {
		t.Fatalf("Shutdown(nil ctx) = %v, want nil", err)
	}
	// ServeConn with nil ctx must not panic (EOF ends handshake cleanly).
	_ = (&Server{}).ServeConn(nilCtx, &bytes.Buffer{}, "")

	// Typed-nil contexts must also be caught before reaching context.WithCancel or ctx.Done().
	var typedNilCtx *panicOnNilContext
	baseLn := &closeTrackingListener{}
	baseSrv := &Server{BaseContext: func(net.Listener) context.Context { return typedNilCtx }}
	if err := baseSrv.Serve(baseLn); !errors.Is(err, errNilBaseContext) || !baseLn.closed {
		t.Fatalf("Serve(typedNil BaseContext) = %v (closed=%v), want errNilBaseContext and closed=true", err, baseLn.closed)
	}
	if err := (&Server{}).Shutdown(typedNilCtx); err != nil {
		t.Fatalf("Shutdown(typedNilCtx) = %v, want nil", err)
	}
	_ = (&Server{}).ServeConn(typedNilCtx, &bytes.Buffer{}, "")
	(&connection{logger: slog.New(slog.DiscardHandler)}).logEvent(typedNilCtx, slog.LevelError, "msg", 1)
}

func TestServerCompressionClamping(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   *int
		want int
	}{
		{"nil_defaults_to_5", nil, defaultCompressionLevel},
		{"unsupported_negative_clamps_to_0", new(-3), minCompressionLevel},
		{"huffman_only_preserved", new(zlib.HuffmanOnly), zlib.HuffmanOnly},
		{"default_compression_preserved", new(zlib.DefaultCompression), zlib.DefaultCompression},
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

	// Self-unwrapping non-SVN wrapper tail must terminate cleanly without spinning.
	out.Reset()
	cyc := &cyclicNonSVNError{}
	cyc.next = cyc
	if err = c.failure(&svn.Error{Code: svn.ErrFSNotFound, Message: "outer", Child: cyc}); err != nil {
		t.Fatalf("failure(cyclic non-SVN child): %v", err)
	}
	decoded, err = rasvn.NewReader(&out).Decode()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(decoded.List[1].List); got != 2 {
		t.Fatalf("cyclic non-SVN chain length = %d, want 2", got)
	}

	// Code-0 peer failure with a positive-code child must normalize the emitted
	// code to ErrFSGeneral while preserving both its message and child chain.
	out.Reset()
	codeZero := &svn.Error{
		Code:    0,
		Message: "peer failure",
		Child:   &svn.Error{Code: svn.ErrFSNotFound, Message: "child detail"},
	}
	if err = c.failure(codeZero); err != nil {
		t.Fatalf("failure(code-0 with child): %v", err)
	}
	decoded, err = rasvn.NewReader(&out).Decode()
	if err != nil {
		t.Fatal(err)
	}
	entries := decoded.List[1].List
	if len(entries) != 2 {
		t.Fatalf("code-0 chain length = %d, want 2", len(entries))
	}
	if entries[0].List[0].Number != uint64(svn.ErrFSGeneral) || string(entries[0].List[1].String) != "peer failure" {
		t.Fatalf("entry[0] = (%d, %q), want (%d, %q)", entries[0].List[0].Number, entries[0].List[1].String, svn.ErrFSGeneral, "peer failure")
	}
	if entries[1].List[0].Number != uint64(svn.ErrFSNotFound) || string(entries[1].List[1].String) != "child detail" {
		t.Fatalf("entry[1] = (%d, %q), want (%d, %q)", entries[1].List[0].Number, entries[1].List[1].String, svn.ErrFSNotFound, "child detail")
	}

	// Joined errors must preserve left-first DFS precedence (wrapped primary
	// beats later cleanup) and prefer *svn.Error over bare svn.Code.
	primary := &svn.Error{Code: svn.ErrFSConflict, Message: "primary failure"}
	cleanup := &svn.Error{Code: svn.ErrFSGeneral, Message: "cleanup failure"}
	out.Reset()
	if err = c.failure(errors.Join(fmt.Errorf("operation: %w", primary), cleanup)); err != nil {
		t.Fatalf("failure(joined primary+cleanup): %v", err)
	}
	decoded, err = rasvn.NewReader(&out).Decode()
	if err != nil {
		t.Fatal(err)
	}
	if got := decoded.List[1].List[0]; got.List[0].Number != uint64(svn.ErrFSConflict) || string(got.List[1].String) != "primary failure" {
		t.Fatalf("joined primary = (%d, %q), want (%d, %q)", got.List[0].Number, got.List[1].String, svn.ErrFSConflict, "primary failure")
	}

	out.Reset()
	explicit := &svn.Error{Code: svn.ErrFSConflict, Message: "explicit svn error"}
	if err = c.failure(errors.Join(svn.ErrFSNotFound, explicit)); err != nil {
		t.Fatalf("failure(joined bare code + *svn.Error): %v", err)
	}
	decoded, err = rasvn.NewReader(&out).Decode()
	if err != nil {
		t.Fatal(err)
	}
	if got := decoded.List[1].List[0]; got.List[0].Number != uint64(svn.ErrFSConflict) || string(got.List[1].String) != "explicit svn error" {
		t.Fatalf("joined *svn.Error preference = (%d, %q), want (%d, %q)", got.List[0].Number, got.List[1].String, svn.ErrFSConflict, "explicit svn error")
	}

	// Wide multi-errors must cap pushed children to the remaining visit budget.
	const wideCount = 100000
	wideChildren := make([]error, wideCount)
	dummy := errors.New("dummy")
	for i := range wideChildren {
		wideChildren[i] = dummy
	}
	wideChildren[maxErrorChainDepth+5] = &svn.Error{Code: svn.ErrFSConflict, Message: "beyond budget"}
	if code, e := boundedSVNError(&wideMultiError{children: wideChildren}); code != svn.ErrFSGeneral || e != nil {
		t.Fatalf("boundedSVNError(wide beyond budget) = (%v, %v), want (ErrFSGeneral, nil)", code, e)
	}
	wideChildren[1] = &svn.Error{Code: svn.ErrFSNotFound, Message: "within budget"}
	if code, e := boundedSVNError(&wideMultiError{children: wideChildren}); code != svn.ErrFSNotFound || e == nil || e.Message != "within budget" {
		t.Fatalf("boundedSVNError(wide within budget) = (%v, %v), want (ErrFSNotFound, \"within budget\")", code, e)
	}
}

func TestReadCommandItemLimit(t *testing.T) {
	t.Parallel()
	// Craft a command tuple with > maxCommandItems tiny empty lists to ensure
	// DecodeLimited rejects item-count DoS when MaxRequestSize == 0.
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

	// Explicitly configured larger MaxRequestSize scales the item budget so
	// large valid requests fitting within MaxRequestSize are accepted.
	scaledLimit := int64(len(payload.String())) + 1024
	cScaled := &connection{
		reader:     rasvn.NewLimitedReader(strings.NewReader(payload.String()), scaledLimit),
		maxRequest: scaledLimit,
	}
	if name, _, err := cScaled.readCommand(); err != nil || name != "log" {
		t.Fatalf("readCommand with scaled MaxRequestSize = (%q, %v), want (\"log\", nil)", name, err)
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

func TestServeRejectsNegativeMaxConnectionsAndClosesListener(t *testing.T) {
	t.Parallel()
	ln := &closeTrackingListener{}
	s := &Server{MaxConnections: -1}
	if err := s.Serve(ln); !errors.Is(err, errInvalidMaxConns) || !ln.closed {
		t.Fatalf("Serve(MaxConnections=-1) = %v (closed=%v), want errInvalidMaxConns and closed=true", err, ln.closed)
	}
}

func TestGetLocksRejectsInvalidDepthWords(t *testing.T) {
	t.Parallel()
	for _, word := range []string{"unknown", "exclude", "bogus"} {
		t.Run(word, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			c := &connection{output: &out, ctx: t.Context()}
			c.writer = rasvn.NewWriter(c)
			params := []rasvn.Item{str(""), rasvn.List(rasvn.Word(word))}
			if err := c.getLocks(t.Context(), params); err != nil {
				t.Fatalf("getLocks(%q) returned transport error %v, want wire failure", word, err)
			}
			decoded, err := rasvn.NewReader(&out).Decode()
			if err != nil {
				t.Fatal(err)
			}
			if len(decoded.List) != 2 || decoded.List[0].Word != wireFailure {
				t.Fatalf("getLocks(%q) reply = %+v, want failure", word, decoded)
			}
			if got := decoded.List[1].List[0].List[0].Number; got != uint64(svn.ErrIncorrectParams) {
				t.Fatalf("getLocks(%q) code = %d, want %d", word, got, svn.ErrIncorrectParams)
			}
		})
	}
}

func TestLargeListHelpersHonorContextCancellation(t *testing.T) {
	t.Parallel()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	lockReqs := []rasvn.Item{rasvn.List(str("a"), rasvn.List())}
	if _, err := parseLockTargets(canceled, lockReqs, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("parseLockTargets(canceled) = %v, want context.Canceled", err)
	}
	if _, err := parseLockTargets(canceled, lockReqs, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("parseLockTargets(unlock, canceled) = %v, want context.Canceled", err)
	}

	tokenItems := []rasvn.Item{rasvn.List(str("a"), str("opaquelocktoken:1"))}
	if _, err := commitTokens(canceled, tokenItems); !errors.Is(err, context.Canceled) {
		t.Fatalf("commitTokens(canceled) = %v, want context.Canceled", err)
	}

	propItemList := []rasvn.Item{rasvn.List(str("svn:log"), str("msg"))}
	if _, err := commitProps(canceled, "msg", propItemList); !errors.Is(err, context.Canceled) {
		t.Fatalf("commitProps(canceled) = %v, want context.Canceled", err)
	}

	if _, err := stringsFrom(canceled, []rasvn.Item{str("trunk")}, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("stringsFrom(canceled) = %v, want context.Canceled", err)
	}
	if _, err := parseRevisions(canceled, []rasvn.Item{rasvn.Number(1)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("parseRevisions(canceled) = %v, want context.Canceled", err)
	}
	if _, err := inheritedItems(canceled, []ra.InheritedProps{{Path: "/"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("inheritedItems(canceled) = %v, want context.Canceled", err)
	}
	c := &connection{output: &bytes.Buffer{}}
	c.writer = rasvn.NewWriter(c)
	if err := c.fileRev(canceled, ra.FileRevision{Path: "/a", Revision: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("fileRev(canceled) = %v, want context.Canceled", err)
	}
	// Cancellation arriving mid-PropDiffs loop must abort before writing metadata or terminator.
	var midOut bytes.Buffer
	cMid := &connection{output: &midOut}
	cMid.writer = rasvn.NewWriter(cMid)
	midCtx := &cancelAfterNErrChecks{Context: t.Context(), remaining: 2}
	err := cMid.fileRev(midCtx, ra.FileRevision{
		Path:     "/a",
		Revision: 1,
		PropDiffs: svn.Props{
			"k1": []byte("v1"),
			"k2": []byte("v2"),
			"k3": []byte("v3"),
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("fileRev(mid-PropDiffs cancel) = %v, want context.Canceled", err)
	}
	if flushErr := cMid.writer.Flush(); flushErr != nil {
		t.Fatal(flushErr)
	}
	if midOut.Len() != 0 {
		t.Fatalf("expected 0 bytes written after mid-PropDiffs cancellation, got %q", midOut.String())
	}

	// parseLockTargets preserves both canonical names and raw wire spellings.
	targets, err := parseLockTargets(t.Context(), []rasvn.Item{rasvn.List(str("/trunk//a.txt"), rasvn.List(str("tok")))}, true)
	if err != nil {
		t.Fatal(err)
	}
	if targets.names[0] != "trunk/a.txt" || targets.originals[0] != "/trunk//a.txt" {
		t.Fatalf("parseLockTargets = (canonical=%q, original=%q)", targets.names[0], targets.originals[0])
	}
}

type cancelAfterNErrChecks struct {
	context.Context
	remaining int
}

func (c *cancelAfterNErrChecks) Err() error {
	if c.remaining <= 0 {
		return context.Canceled
	}
	c.remaining--
	return nil
}

func TestLogEventSanitizesControlCharacters(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := &connection{
		logger:  logger,
		host:    "10.0.0.1\r\nFAKE=1",
		user:    "alice\x1b[31m\x00",
		logRepo: "repo\t\u0085x",
		ctx:     t.Context(),
	}
	c.logEvent(t.Context(), slog.LevelInfo, "open", 0)
	logged := buf.String()
	// Strip the single trailing newline written by slog.TextHandler itself.
	trimmed := strings.TrimSuffix(logged, "\n")
	if strings.ContainsAny(trimmed, "\r\n\x00\x1b\t") || strings.ContainsRune(trimmed, '\u0085') {
		t.Fatalf("logEvent leaked control characters into log line: %q", logged)
	}
	if !strings.Contains(trimmed, `host="10.0.0.1??FAKE=1"`) || !strings.Contains(trimmed, "user=alice?[31m?") || !strings.Contains(trimmed, "repo=repo??x") {
		t.Fatalf("unexpected sanitized log output: %q", trimmed)
	}
}

func TestTypedNilSVNErrorAndReadNameHardening(t *testing.T) {
	t.Parallel()
	var typedNil *svn.Error
	var errIface error = typedNil
	if code, se := boundedSVNError(errIface); code != svn.ErrFSGeneral || se != nil {
		t.Fatalf("boundedSVNError(typed-nil *svn.Error) = (%v, %v), want (ErrFSGeneral, nil)", code, se)
	}
	joined := errors.Join(errIface, svn.NewError(svn.ErrFSConflict, "real conflict"))
	if code, se := boundedSVNError(joined); code != svn.ErrFSConflict || se == nil || se.Message != "real conflict" {
		t.Fatalf("boundedSVNError(Join(typed-nil, ErrFSConflict)) = (%v, %v), want ErrFSConflict", code, se)
	}

	// lockError must handle both a bare typed-nil *svn.Error and one joined before
	// a real SVN error without panicking during code lookup.
	var lockConn connection
	if got := lockConn.lockError(t.Context(), "a.txt", svn.InvalidRevnum, errIface); got != nil {
		t.Fatalf("lockError(typed-nil *svn.Error) = %v, want nil", got)
	}
	joinUnauth := errors.Join(errIface, svn.NewError(svn.ErrRANotAuthorized, "denied"))
	if got := lockConn.lockError(t.Context(), "a.txt", svn.InvalidRevnum, joinUnauth); !errors.Is(got, svn.ErrRANotAuthorized) {
		t.Fatalf("lockError(Join(typed-nil, ErrRANotAuthorized)) = %v, want ErrRANotAuthorized", got)
	}

	for _, bad := range []string{"..", "../a", "a/..", "a/../b", "a\x00b"} {
		if _, err := readName(bad); !errors.Is(err, svn.ErrRASvnMalformedData) {
			t.Fatalf("readName(%q) = %v, want ErrRASvnMalformedData", bad, err)
		}
	}
	for _, valid := range []string{"", "trunk/pkg/a..b/..hidden/file.go"} {
		if got, err := readName(valid); err != nil || got != valid {
			t.Fatalf("readName(%q) = (%q, %v), want (%q, nil)", valid, got, err, valid)
		}
	}

	// extraLogPropItems returns nil for standard-only revprops and sorts extra revprops.
	stdOnly := svn.Props{"svn:author": []byte("alice"), "svn:date": []byte("2026-01-01T00:00:00.000000Z"), "svn:log": []byte("msg")}
	if got := extraLogPropItems(stdOnly); got != nil {
		t.Fatalf("extraLogPropItems(stdOnly) = %+v, want nil", got)
	}
	withExtra := svn.Props{"svn:author": []byte("alice"), "z:custom": []byte("2"), "a:custom": []byte("1")}
	extra := extraLogPropItems(withExtra)
	if len(extra) != 2 || string(extra[0].List[0].String) != "a:custom" || string(extra[1].List[0].String) != "z:custom" {
		t.Fatalf("extraLogPropItems(withExtra) = %+v", extra)
	}
}
