package rasvn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	protocolVersion = 2
	defaultSVNPort  = "3690"
	// maxClientResponseBytes caps a single decoded svn:// server wire item.
	// It accommodates MaxStringLength (64 MiB) plus list/property framing while
	// preventing an unbounded peer reply from exhausting client memory.
	maxClientResponseBytes = 128 << 20
	// maxFailureChainDepth bounds linked *svn.Error chains constructed from
	// untrusted server failure responses.
	maxFailureChainDepth = 64
	// failureItemsPerChainEntry budgets wire items per retained chain entry,
	// leaving headroom for command-error wrappers and truncated entries.
	failureItemsPerChainEntry = 16
	// maxFailureResponseItems includes the payload list and all decoded
	// failure items; a standard error tuple consumes five items.
	maxFailureResponseItems = 1 + maxFailureChainDepth*failureItemsPerChainEntry
	// maxFailureResponseBytes accommodates up to 16 MiB hook stderr diagnostics
	// (matching repos.maxHookOutputBytes) plus wrapper/source strings while
	// keeping failure payloads well below maxClientResponseBytes.
	maxFailureResponseBytes = 18 << 20
	// maxFailureExcerptBytes bounds each server error excerpt copied into a
	// truncation diagnostic so huge wire messages cannot amplify memory use.
	maxFailureExcerptBytes = 256

	wireStatusSuccess = "success"
	wireStatusFailure = "failure"
	wireStatusStep    = "step"
)

var errNilConnection = errors.New("DialContext returned neither a connection nor an error")

func nonNilContext(ctx context.Context) context.Context {
	if isNilInterface(ctx) {
		return context.Background()
	}
	return ctx
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	k := rv.Kind()
	return (k == reflect.Pointer || k == reflect.Interface || k == reflect.Slice ||
		k == reflect.Map || k == reflect.Func || k == reflect.Chan) && rv.IsNil()
}

type connection struct {
	stream             io.ReadWriteCloser
	reader             *Reader
	writer             *Writer
	callbacks          *ra.Callbacks
	username           string
	password           string
	realmPrefix        string
	authenticatedRealm string
	tunneled           bool
	confidential       bool // A configurable tunnel does not guarantee confidentiality.
	mu                 sync.Mutex
	closed             atomic.Bool
}

type handshakeInfo struct {
	uuid          string
	repositoryURL string
	capabilities  map[string]bool
}

func svnEndpoint(parsed *url.URL) (string, string) {
	port := strings.TrimLeft(parsed.Port(), "0")
	if port == "" {
		port = defaultSVNPort
	}
	host := parsed.Hostname()
	return net.JoinHostPort(host, port), "<svn://" + host + ":" + port + "> "
}

func dialConnection(ctx context.Context, parsed *url.URL, callbacks *ra.Callbacks) (*connection, error) {
	ctx = nonNilContext(ctx)
	host, prefix := svnEndpoint(parsed)
	unknownHost := fmt.Sprintf("Unknown hostname '%s'", parsed.Hostname())
	if parsed.Hostname() == "" {
		return nil, ra.DialError(&net.DNSError{Err: "no such host", IsNotFound: true}, "", unknownHost)
	}
	dial := (&net.Dialer{}).DialContext
	if callbacks != nil && callbacks.DialContext != nil {
		dial = callbacks.DialContext
	}
	stream, err := dial(ctx, "tcp", host)
	if err == nil && isNilInterface(stream) {
		err = errNilConnection
	}
	if err != nil {
		if dialErr := ra.DialError(err, fmt.Sprintf("Can't connect to host '%s'", parsed.Hostname()), unknownHost); dialErr != nil {
			return nil, dialErr
		}
		return nil, fmt.Errorf("dial svn server %s: %w", host, err)
	}
	username, password := "", ""
	if parsed.User != nil {
		username = parsed.User.Username()
		password, _ = parsed.User.Password()
	}
	conn := newConnection(stream, callbacks, username, password, false)
	conn.realmPrefix = prefix
	return conn, nil
}

func newConnection(stream io.ReadWriteCloser, callbacks *ra.Callbacks, username, password string, tunneled bool) *connection {
	if callbacks == nil {
		callbacks = &ra.Callbacks{}
	}
	return &connection{
		stream: stream, reader: NewLimitedReader(stream, maxClientResponseBytes), writer: NewWriter(stream), callbacks: callbacks,
		username: username, password: password, tunneled: tunneled,
	}
}

func (conn *connection) handshake(ctx context.Context, rawURL string) (_ *handshakeInfo, resultErr error) {
	ctx = nonNilContext(ctx)
	conn.mu.Lock()
	defer conn.mu.Unlock()
	defer func() { resultErr = normalizeContextError(ctx, resultErr) }()
	stop, err := conn.interruptOnCancel(ctx)
	if err != nil {
		return nil, err
	}
	defer stop()

	greeting, err := conn.readResponse()
	if err != nil {
		return nil, err
	}
	if len(greeting) < 4 || greeting[0].Kind != NumberKind || greeting[1].Kind != NumberKind ||
		greeting[0].Number > protocolVersion || greeting[1].Number < protocolVersion {
		return nil, malformed("server does not support protocol version %d", protocolVersion)
	}
	negotiated := make(map[string]bool)
	if greeting[3].Kind != ListKind {
		return nil, malformed("server capabilities are not a list")
	}
	if err = addCapabilities(negotiated, greeting[3].List, "server"); err != nil {
		return nil, err
	}
	capabilities := List(
		Word("edit-pipeline"), Word("svndiff1"), Word("accepts-svndiff2"), Word("absent-entries"),
		Word("depth"), Word("mergeinfo"), Word("log-revprops"),
	)
	response := List(Number(protocolVersion), capabilities, String([]byte(rawURL)), String([]byte(txnUserAgent)), List())
	if err = conn.write(response); err != nil {
		return nil, err
	}
	if err = conn.authenticate(ctx); err != nil {
		return nil, err
	}
	repository, err := conn.readResponse()
	if err != nil {
		return nil, err
	}
	if len(repository) < 3 || repository[0].Kind != StringKind || repository[1].Kind != StringKind || repository[2].Kind != ListKind {
		return nil, malformed("invalid repository information")
	}
	if err = addCapabilities(negotiated, repository[2].List, "repository"); err != nil {
		return nil, err
	}
	return &handshakeInfo{
		uuid: string(repository[0].String), repositoryURL: string(repository[1].String), capabilities: negotiated,
	}, nil
}

func addCapabilities(negotiated map[string]bool, items []Item, source string) error {
	for _, item := range items {
		if item.Kind != WordKind {
			return malformed("%s capability is not a word", source)
		}
		negotiated[item.Word] = true
	}
	return nil
}

func (conn *connection) command(ctx context.Context, name string, parameters ...Item) ([]Item, error) {
	var result []Item
	err := conn.streamCommand(ctx, name, func(context.Context) error {
		var err error
		result, err = conn.readResponse()
		return err
	}, parameters...)
	return result, err
}

func (conn *connection) streamCommand(ctx context.Context, name string, body func(context.Context) error, parameters ...Item) (resultErr error) {
	ctx = nonNilContext(ctx)
	conn.mu.Lock()
	defer conn.mu.Unlock()
	defer func() { resultErr = normalizeContextError(ctx, resultErr) }()
	stop, err := conn.interruptOnCancel(ctx)
	if err != nil {
		return err
	}
	defer stop()
	if err := conn.write(List(Word(name), List(parameters...))); err != nil {
		return err
	}
	if err := conn.authenticate(ctx); err != nil {
		return err
	}
	return body(ctx)
}

func (conn *connection) authenticate(ctx context.Context) error {
	ctx = nonNilContext(ctx)
	request, err := conn.readResponse()
	if err != nil {
		return err
	}
	if len(request) < 2 || request[0].Kind != ListKind || request[1].Kind != StringKind {
		_ = conn.closeStream()
		return malformed("invalid authentication request")
	}
	if len(request[0].List) == 0 {
		return nil
	}
	mechanisms := make([]string, 0, len(request[0].List))
	for _, item := range request[0].List {
		if item.Kind != WordKind {
			_ = conn.closeStream()
			return malformed("authentication mechanism is not a word")
		}
		mechanisms = append(mechanisms, item.Word)
	}
	return conn.runSASL(ctx, mechanisms, string(request[1].String))
}

func (conn *connection) write(item Item) error {
	return conn.writer.write(item)
}

func (conn *connection) readResponse() ([]Item, error) {
	status, payload, err := conn.reader.decodeResponse(maxFailureResponseItems, maxFailureResponseBytes)
	if err != nil {
		_ = conn.closeStream()
		return nil, err
	}
	switch status {
	case wireStatusSuccess:
		return payload, nil
	case wireStatusFailure:
		return nil, decodeFailure(payload)
	default:
		return nil, malformed("unknown response status %q", status)
	}
}

func failureExcerpt(s string) string {
	if len(s) <= maxFailureExcerptBytes {
		return s
	}
	n := maxFailureExcerptBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

func decodeFailure(items []Item) error {
	var child error
	var tail, root *svn.Error
	var commandErrMsg []byte
	hasCommandErr := false
	nonCmdCount := 0
	for _, fields := range slices.Backward(items) {
		if fields.Kind != ListKind || len(fields.List) < 4 || fields.List[0].Kind != NumberKind || fields.List[1].Kind != StringKind || fields.List[0].Number > math.MaxInt32 {
			return malformed("invalid error response")
		}
		code := svn.Code(fields.List[0].Number) //nolint:gosec // bounded by math.MaxInt32 above
		if code == svn.ErrRASvnCmdErr {
			commandErrMsg = fields.List[1].String
			hasCommandErr = true
			continue
		}
		nonCmdCount++
		if nonCmdCount > maxFailureChainDepth {
			continue
		}
		node := &svn.Error{Code: code, Message: string(fields.List[1].String), Child: child}
		child = node
		if nonCmdCount == 1 {
			root = node
		}
		if nonCmdCount == maxFailureChainDepth-1 {
			tail = node
		}
	}
	if child == nil {
		if !hasCommandErr {
			return malformed("empty error response")
		}
		return &svn.Error{Code: svn.ErrRASvnCmdErr, Message: string(commandErrMsg)}
	}
	if nonCmdCount > maxFailureChainDepth {
		detail := failureExcerpt(tail.Error())
		if rootExcerpt := failureExcerpt(root.Error()); rootExcerpt != detail {
			detail += ": " + rootExcerpt
		}
		return &svn.Error{
			Code:    svn.ErrRASvnMalformedData,
			Message: fmt.Sprintf("error response chain truncated (%d entries, limit %d): %s", nonCmdCount, maxFailureChainDepth, detail),
			Child:   tail,
		}
	}
	return child
}

func (conn *connection) interruptOnCancel(ctx context.Context) (func(), error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn.closed.Load() {
		return nil, svn.ErrRASvnConnectionClosed
	}
	if ctx.Done() == nil {
		return func() {}, nil
	}
	// A cancelled operation can leave a partial frame. Never reuse the stream.
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = conn.closeStream(); close(done) })
	return func() {
		if !stop() {
			<-done
		}
	}, nil
}

func (conn *connection) Close() error {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	return conn.closeStream()
}

func (conn *connection) closeStream() error {
	if conn.closed.Swap(true) || conn.stream == nil {
		return nil
	}
	return conn.stream.Close()
}

func normalizeContextError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	var networkError net.Error
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) && errors.As(err, &networkError) && networkError.Timeout() {
		return context.DeadlineExceeded
	}
	if errors.Is(err, net.ErrClosed) {
		return svn.Wrap(svn.ErrRASvnConnectionClosed, "", err)
	}
	return err
}
