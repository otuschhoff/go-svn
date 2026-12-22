package rasvn

import (
	"context"
	"errors"
	"sort"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func (conn *connection) lockPath(ctx context.Context, path string, revision svn.Revnum, comment string, steal bool) (*svn.Lock, error) {
	items, err := conn.command(ctx, "lock", String([]byte(path)), optionalText(comment), Word(boolWord(steal)), optionalRevision(revision))
	if err != nil {
		return nil, err
	}
	if len(items) != 1 || items[0].Kind != ListKind {
		return nil, malformed("invalid lock response")
	}
	return parseLock(items[0].List)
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
	if writeErr := conn.write(List(Word(command), List(parameters...))); writeErr != nil {
		return writeErr
	}
	if authErr := conn.authenticate(ctx); authErr != nil {
		return authErr
	}
	results, err := conn.readLockResults(command, paths)
	if err != nil {
		return err
	}
	_, finalErr := conn.readResponse()
	conn.mu.Unlock()
	unlocked = true
	var callbackErr error
	for _, result := range results {
		callbackErr = result.err
		if callback != nil {
			callbackErr = callback(result.path, result.lock, result.err)
		}
		if callbackErr != nil {
			break
		}
	}
	return errors.Join(callbackErr, finalErr)
}

func (conn *connection) readLockResults(command string, paths []string) ([]lockResult, error) {
	results := make([]lockResult, 0, len(paths))
	err := conn.readItems(func(item Item) error {
		if len(results) >= len(paths) || !isCommand(item) {
			return malformed("invalid %s response", command)
		}
		result := lockResult{path: paths[len(results)]}
		args := item.List[1].List
		switch item.List[0].Word {
		case "success":
			switch {
			case command == "lock-many":
				result.lock, result.err = parseLock(args)
			case len(args) == 1 && args[0].Kind == StringKind:
				result.path = string(args[0].String)
			default:
				return malformed("invalid unlock-many success")
			}
		case "failure":
			result.err = decodeFailure(args)
		default:
			return malformed("invalid %s status %q", command, item.List[0].Word)
		}
		results = append(results, result)
		return nil
	})
	if err != nil {
		return nil, err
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
