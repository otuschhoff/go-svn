package rasvn

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	txnClientCompatVersion = "1.14.5"
	txnUserAgent           = "go-svn/0"
)

type commitEditor struct {
	*wireEditor
	conn          *connection
	callback      func(*ra.CommitInfo) error
	repositoryURL string
	response      chan error
}

func (session *Session) startCommit(ctx context.Context, revprops svn.Props, lockTokens map[string]string, keepLocks bool, callback func(*ra.CommitInfo) error) (_ delta.Editor, resultErr error) {
	parameters, err := session.commitParameters(revprops, lockTokens, keepLocks)
	if err != nil {
		return nil, err
	}
	conn := session.conn
	conn.mu.Lock()
	defer func() {
		resultErr = normalizeContextError(ctx, resultErr)
		if resultErr != nil {
			conn.mu.Unlock()
		}
	}()
	stop, err := conn.interruptOnCancel(ctx)
	if err != nil {
		return nil, err
	}
	defer stop()
	if err := conn.write(List(Word("commit"), List(parameters...))); err != nil {
		return nil, err
	}
	if err := conn.authenticate(ctx); err != nil {
		return nil, err
	}
	if _, err := conn.readResponse(); err != nil {
		return nil, err
	}
	version := 0
	if session.capabilities["accepts-svndiff2"] {
		version = 2
	} else if session.capabilities["svndiff1"] {
		version = 1
	}
	editor := &commitEditor{conn: conn, callback: callback, repositoryURL: session.repositoryURL, response: make(chan error, 1)}
	editor.wireEditor = newEditor(conn.writer, version, editor.pendingResponse)
	editor.interruptOnCancel = conn.interruptOnCancel
	editor.onEarlyAbort = conn.mu.Unlock
	go func() {
		var err error
		defer func() {
			if recover() != nil {
				err = errors.New("rasvn: commit response panic")
			}
			editor.response <- err
		}()
		_, err = conn.readResponse()
	}()
	return editor, nil
}

func (session *Session) commitParameters(revprops svn.Props, lockTokens map[string]string, keepLocks bool) ([]Item, error) {
	hasCommitRevprops := session.capabilities[string(ra.CapabilityCommitRevprops)]
	logMessage, hasLogMessage := revprops["svn:log"]
	if !hasCommitRevprops {
		if !hasLogMessage {
			return nil, fmt.Errorf("%w: a log message is required by this server", svn.ErrBadPropertyValue)
		}
		if len(revprops) > 1 {
			return nil, fmt.Errorf("%w: server does not support commit revision properties", svn.ErrRANotImplemented)
		}
	}
	props := cloneProps(revprops)
	if hasCommitRevprops && session.capabilities[string(ra.CapabilityEphemeralTxnprops)] {
		props["svn:txn-client-compat-version"] = []byte(txnClientCompatVersion)
		props["svn:txn-user-agent"] = []byte(txnUserAgent)
	}
	if !hasLogMessage {
		logMessage = []byte{}
	}
	parameters := []Item{String(logMessage), lockTokenItems(lockTokens), Word(boolWord(keepLocks))}
	if hasCommitRevprops {
		parameters = append(parameters, propertyItems(props))
	}
	return parameters, nil
}

func (editor *commitEditor) CloseEdit(ctx context.Context) error {
	editor.mu.Lock()
	defer editor.mu.Unlock()
	if editor.done {
		return fmt.Errorf("%w: commit editor is already complete", svn.ErrIncorrectParams)
	}
	editor.done = true
	unlocked := false
	defer func() {
		if !unlocked {
			editor.conn.mu.Unlock()
		}
	}()
	if err := editor.finish(ctx, "close-edit"); err != nil {
		_ = editor.writeCommand("abort-edit")
		return normalizeContextError(ctx, err)
	}
	stop, err := editor.conn.interruptOnCancel(ctx)
	if err != nil {
		_ = editor.conn.closeStream()
		return err
	}
	if authenticateErr := editor.conn.authenticate(ctx); authenticateErr != nil {
		stop()
		_ = editor.conn.closeStream()
		return normalizeContextError(ctx, authenticateErr)
	}
	item, err := editor.conn.reader.Decode()
	stop()
	if err != nil {
		_ = editor.conn.closeStream()
		return normalizeContextError(ctx, err)
	}
	info, err := parseCommitInfo(item, editor.repositoryURL)
	if err != nil {
		return err
	}
	editor.conn.mu.Unlock()
	unlocked = true
	if editor.callback != nil {
		return editor.callback(info)
	}
	return nil
}

func (editor *commitEditor) AbortEdit(ctx context.Context) error {
	editor.mu.Lock()
	defer editor.mu.Unlock()
	if editor.done {
		return nil
	}
	editor.done = true
	defer editor.conn.mu.Unlock()
	return editor.finish(ctx, "abort-edit")
}

func (editor *commitEditor) finish(ctx context.Context, command string) error {
	stop, err := editor.conn.interruptOnCancel(ctx)
	if err != nil {
		_ = editor.conn.closeStream()
		<-editor.response //nolint:errcheck // Cancellation takes precedence over the interrupted read.
		editor.response = nil
		return err
	}
	defer stop()
	written := make(chan error, 1)
	go func() {
		var writeCmdErr error
		defer func() {
			if recover() != nil {
				writeCmdErr = errors.New("rasvn: commit write panic")
			}
			written <- writeCmdErr
		}()
		writeCmdErr = editor.writeCommand(command)
	}()
	var writeErr, responseErr error
	for written != nil || editor.response != nil {
		select {
		case writeErr = <-written:
			written = nil
			if writeErr != nil {
				_ = editor.conn.closeStream()
			}
		case responseErr = <-editor.response:
			editor.response = nil
			var peer *svn.Error
			if responseErr != nil && !errors.As(responseErr, &peer) {
				_ = editor.conn.closeStream()
			}
		}
	}
	return normalizeContextError(ctx, errors.Join(writeErr, responseErr))
}

func (editor *commitEditor) pendingResponse() error {
	select {
	case err := <-editor.response:
		var peer *svn.Error
		if !errors.As(err, &peer) {
			_ = editor.conn.closeStream()
		}
		if err == nil {
			return malformed("successful edit response arrived before close-edit")
		}
		return err
	default:
		return nil
	}
}

func parseCommitInfo(item Item, repositoryURL string) (*ra.CommitInfo, error) {
	if item.Kind != ListKind || len(item.List) < 3 {
		return nil, malformed("invalid commit info")
	}
	rev, err := parseItemRevnum(item.List[0])
	if err != nil {
		return nil, err
	}
	info := &ra.CommitInfo{Revision: rev, ReposRoot: repositoryURL}
	date, err := optionalItemString(item.List[1])
	if err != nil {
		return nil, malformedCause(err, "invalid commit date")
	}
	if date != "" {
		info.Date, err = time.Parse(time.RFC3339Nano, date)
		if err != nil {
			return nil, malformedCause(err, "invalid commit date")
		}
	}
	info.Author, err = optionalItemString(item.List[2])
	if err != nil {
		return nil, malformedCause(err, "invalid commit author")
	}
	if len(item.List) > 3 {
		info.PostCommitError, err = optionalItemString(item.List[3])
		if err != nil {
			return nil, malformedCause(err, "invalid post-commit error")
		}
	}
	return info, nil
}

func optionalItemString(item Item) (string, error) {
	if item.Kind != ListKind || len(item.List) > 1 || len(item.List) == 1 && item.List[0].Kind != StringKind {
		return "", errors.New("invalid optional string")
	}
	if len(item.List) == 0 {
		return "", nil
	}
	return string(item.List[0].String), nil
}

func propertyItems(props svn.Props) Item {
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	items := make([]Item, 0, len(names))
	for _, name := range names {
		items = append(items, List(String([]byte(name)), String(props[name])))
	}
	return List(items...)
}

func lockTokenItems(tokens map[string]string) Item {
	paths := make([]string, 0, len(tokens))
	for path := range tokens {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	items := make([]Item, 0, len(paths))
	for _, path := range paths {
		items = append(items, List(String([]byte(path)), String([]byte(tokens[path]))))
	}
	return List(items...)
}

func optionalText(value string) Item {
	if value == "" {
		return List()
	}
	return List(String([]byte(value)))
}

func cloneProps(props svn.Props) svn.Props {
	clone := make(svn.Props, len(props)+2)
	for name, value := range props {
		clone[name] = append([]byte(nil), value...)
	}
	return clone
}
