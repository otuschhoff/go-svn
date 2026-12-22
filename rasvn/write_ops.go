package rasvn

import (
	"context"
	"errors"
	"sort"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func (session *Session) lockMany(ctx context.Context, paths []string, comment Item, steal bool, entries Item, callback ra.LockCallback) error {
	return session.conn.lockBatch(ctx, "lock-many", paths, callback, comment, Word(boolWord(steal)), entries)
}

func (session *Session) unlockMany(ctx context.Context, paths []string, breakLock bool, entries Item, callback ra.LockCallback) error {
	return session.conn.lockBatch(ctx, "unlock-many", paths, callback, Word(boolWord(breakLock)), entries)
}

type lockResult struct {
	path string
	lock *svn.Lock
	err  error
}

func (conn *connection) lockBatch(ctx context.Context, command string, paths []string, callback ra.LockCallback, parameters ...Item) (resultErr error) {
	conn.mu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			conn.mu.Unlock()
		}
	}()
	defer func() { resultErr = normalizeContextError(ctx, resultErr) }()
	stop, err := conn.interruptOnCancel(ctx)
	if err != nil {
		return err
	}
	defer stop()
	if err = conn.write(List(Word(command), List(parameters...))); err != nil {
		return err
	}
	if err = conn.authenticate(ctx); err != nil {
		return err
	}
	results, err := conn.readLockResults(command, paths)
	if err != nil {
		return err
	}
	// Drain the response and release the connection before invoking callbacks.
	_, finalErr := conn.readResponse()
	conn.mu.Unlock()
	unlocked = true
	for _, result := range results {
		callbackErr := result.err
		if callback != nil {
			callbackErr = callback(result.path, result.lock, result.err)
		}
		if callbackErr != nil {
			if finalErr != nil {
				return errors.Join(callbackErr, finalErr)
			}
			return callbackErr
		}
	}
	return finalErr
}

func (conn *connection) readLockResults(command string, paths []string) ([]lockResult, error) {
	results := make([]lockResult, 0, len(paths))
	for {
		item, err := conn.reader.Decode()
		if err != nil {
			return nil, err
		}
		if item.Kind == WordKind && item.Word == "done" {
			break
		}
		if len(results) >= len(paths) || item.Kind != ListKind || len(item.List) != 2 || item.List[0].Kind != WordKind || item.List[1].Kind != ListKind {
			return nil, malformed("invalid %s response", command)
		}
		result := lockResult{path: paths[len(results)]}
		status, args := item.List[0].Word, item.List[1].List
		switch {
		case status == "failure":
			result.err = decodeFailure(args)
		case status != "success":
			return nil, malformed("invalid %s status %q", command, status)
		case command == "lock-many":
			result.lock, result.err = parseLock(args)
		case len(args) == 1 && args[0].Kind == StringKind:
			result.path = string(args[0].String)
		default:
			return nil, malformed("invalid unlock-many success")
		}
		results = append(results, result)
	}
	if len(results) != len(paths) {
		return nil, malformed("%s returned %d statuses for %d paths", command, len(results), len(paths))
	}
	return results, nil
}

func sortedRevisionPaths(values map[string]svn.Revnum) []string {
	paths := make([]string, 0, len(values))
	for path := range values {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func sortedStringPaths(values map[string]string) []string {
	paths := make([]string, 0, len(values))
	for path := range values {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}
