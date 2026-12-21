package fsfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

type Transaction struct {
	filesystem *FS
	name       string
	base       svn.Revnum
	mu         sync.Mutex
	root       *TxnRoot
	changes    map[string]fsapi.PathChange
	nextNode   int64
	protoSize  int64
	entries    []p2lEntry
	textReps   map[string]repCandidate
	nextCopy   int64
	changeSize int64

	batchReps  bool // OpenTxn may serve just one DAV request, unlike BeginTxn.
	deltaBases map[*os.File]struct{}

	legacyIDs     map[string]string
	legacyChanges os.FileInfo // Pre-1.5 transaction names can be reused.

	syncCurrentDir func(string) error // test override for the sync after renaming current
}

func (filesystem *FS) BeginTxn(ctx context.Context, base svn.Revnum) (fsapi.Txn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if filesystem.config.EnableRepSharing {
		if _, err := resolveRepCacheDriver(filesystem.repCacheDriver); err != nil {
			return nil, err
		}
	}
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return nil, err
	}
	if base < 0 || base > youngest {
		return nil, fmt.Errorf("%w: revision %d", svn.ErrFSNoSuchRevision, base)
	}
	if filesystem.format.Number < 3 {
		t := &Transaction{filesystem: filesystem, base: base}
		if err := t.create(ctx); err != nil {
			return nil, err
		}
		return t, nil
	}
	var transaction *Transaction
	err = filesystem.withDBLock(ctx, "txn-current-lock", func() error {
		currentPath := filepath.Join(filesystem.path, "db", "txn-current")
		data, readErr := os.ReadFile(currentPath)
		if readErr != nil {
			return readErr
		}
		sequence, parseErr := strconv.ParseInt(string(trimSpace(data)), 36, 64)
		if parseErr != nil || sequence < 0 {
			return fmt.Errorf("%w: invalid transaction sequence", svn.ErrFSCorrupt)
		}
		name := strconv.FormatInt(int64(base), 10) + "-" + strconv.FormatInt(sequence, 36)
		transaction = &Transaction{filesystem: filesystem, name: name, base: base, batchReps: true}
		if createErr := transaction.create(ctx); createErr != nil {
			return createErr
		}
		if writeErr := writeFileAtomic(currentPath, []byte(strconv.FormatInt(sequence+1, 36)+"\n"), 0o666); writeErr != nil {
			_ = transaction.remove()
			return writeErr
		}
		return nil
	})
	return transaction, err
}

func (transaction *Transaction) Name() string { return transaction.name }
func (transaction *Transaction) BaseRevision() svn.Revnum {
	transaction.mu.Lock()
	defer transaction.mu.Unlock()
	return transaction.base
}

func (transaction *Transaction) Root(ctx context.Context) (fsapi.TxnRoot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	transaction.mu.Lock()
	defer transaction.mu.Unlock()
	if err := transaction.checkFresh(); err != nil {
		return nil, err
	}
	return transaction.root, nil
}

func (transaction *Transaction) Properties(ctx context.Context) (svn.Props, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := os.Open(transaction.path("props"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return hashfile.Read(file)
}

func (transaction *Transaction) ChangeProperty(ctx context.Context, name string, value []byte) error {
	// libsvn_fs/fs-loader.c:941-946,976-1001. Only FS flags may preserve a client date.
	switch name {
	case "svn:check-ood", "svn:check-locks", "svn:client-date":
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("Attempt to modify internal transaction property '%s'", name))
	}
	if name == "" {
		return fmt.Errorf("%w: empty transaction property name", svn.ErrIncorrectParams)
	}
	return transaction.withLock(ctx, func() error {
		properties, err := transaction.Properties(ctx)
		if err != nil {
			return err
		}
		if value == nil {
			delete(properties, name)
		} else {
			properties[name] = append([]byte(nil), value...)
		}
		return writeTxnHash(transaction.path("props"), properties)
	})
}

func (transaction *Transaction) Abort(ctx context.Context) error {
	defer transaction.filesystem.Close()
	if err := transaction.withLock(context.WithoutCancel(ctx), transaction.removeData); err != nil {
		return err
	}
	return transaction.finishRemoval()
}

func (transaction *Transaction) create(ctx context.Context) error {
	revisionRoot, err := transaction.filesystem.revisionRoot(ctx, transaction.base)
	if err != nil {
		return err
	}
	node := newTxnNode(revisionRoot, "/", revisionRoot.root)
	transaction.root = &TxnRoot{transaction: transaction, node: node}
	transaction.changes = make(map[string]fsapi.PathChange)
	if transaction.filesystem.format.Number < 3 {
		// transaction.c:1093: mkdir reserves a decimal suffix, not a base-36 sequence.
		for i := 1; ; i++ {
			if i > 99999 {
				return svn.ErrIOUniqueNamesExhausted
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			transaction.name = fmt.Sprintf("%d-%d", transaction.base, i)
			err := os.Mkdir(transaction.directory(), 0o777)
			if errors.Is(err, os.ErrExist) {
				continue
			}
			if err != nil {
				return err
			}
			break
		}
	} else if err := os.Mkdir(transaction.directory(), 0o777); err != nil {
		return err
	}
	properties := svn.Props{"svn:date": []byte(svn.FormatDate(time.Now().UTC()))}
	if err := writeTxnHash(transaction.path("props"), properties); err != nil {
		_ = transaction.remove()
		return err
	}
	for name, data := range map[string][]byte{
		"node.0.0": transaction.nodeRecord(node, node.baseNode.Text, node.baseNode.Properties),
		"changes":  nil,
		"next-ids": []byte("0 0\n\x00"),
	} {
		if err := os.WriteFile(transaction.path(name), data, 0o666); err != nil {
			_ = transaction.remove()
			return err
		}
	}
	if transaction.filesystem.format.Number < 3 {
		transaction.legacyChanges, err = os.Stat(transaction.path("changes"))
		if err != nil {
			_ = transaction.remove()
			return err
		}
	}
	protorev := transaction.protorevPath()
	if err := os.WriteFile(protorev, nil, 0o666); err != nil {
		_ = transaction.remove()
		return err
	}
	if err := os.WriteFile(protorev+"-lock", nil, 0o666); err != nil {
		_ = transaction.remove()
		return err
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, transaction.remove())
	}
	return nil
}

func (transaction *Transaction) withLock(ctx context.Context, action func() error) error {
	transaction.mu.Lock()
	defer transaction.mu.Unlock()
	// transaction.c:303-353: fail rather than wait for another writer.
	return transaction.filesystem.withRepoLock(ctx, transaction.protoRelative()+"-lock", true, func() error {
		if transaction.legacyChanges != nil {
			if _, err := transaction.statChanges(); err != nil {
				return err
			}
		}
		return action()
	})
}

func (transaction *Transaction) remove() error {
	if transaction.filesystem.format.Number >= 3 {
		if err := transaction.removeData(); err != nil {
			return err
		}
	}
	return transaction.finishRemoval()
}

func (transaction *Transaction) finishRemoval() error {
	if transaction.filesystem.format.Number < 3 {
		return os.RemoveAll(transaction.directory())
	}
	return removeIfExists(transaction.protorevPath() + "-lock")
}

func (transaction *Transaction) removeData() error {
	// A failed edit may abandon a window handler without calling Close.
	for base := range transaction.deltaBases {
		base.Close()
	}
	transaction.deltaBases = nil
	if transaction.filesystem.format.Number < 3 {
		// Invalidate under lock; Windows needs rev-lock closed before removing the directory.
		return os.Remove(transaction.path("changes"))
	}
	var result error
	for _, name := range []string{transaction.directory(), transaction.protorevPath()} {
		if err := os.RemoveAll(name); err != nil && !errors.Is(err, os.ErrNotExist) && result == nil {
			result = err
		}
	}
	return result
}

func removeIfExists(name string) error {
	err := os.Remove(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (transaction *Transaction) directory() string {
	return filepath.Join(transaction.filesystem.path, "db", "transactions", transaction.name+".txn")
}

func (transaction *Transaction) path(name string) string {
	return filepath.Join(transaction.directory(), name)
}

func (transaction *Transaction) protorevPath() string {
	return filepath.Join(transaction.filesystem.path, "db", transaction.protoRelative())
}

func (transaction *Transaction) protoRelative() string {
	if transaction.filesystem.format.Number < 3 {
		return filepath.Join("transactions", transaction.name+".txn", "rev")
	}
	return filepath.Join("txn-protorevs", transaction.name+".rev")
}

func writeHashAtomic(name string, properties svn.Props) error {
	var data bytes.Buffer
	if err := hashfile.Write(&data, properties); err != nil {
		return err
	}
	return writeFileAtomic(name, data.Bytes(), 0o444)
}

func writeFileAtomic(name string, data []byte, mode os.FileMode) error {
	if err := replaceFile(name, data, mode); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(name))
}

func replaceFile(name string, data []byte, mode os.FileMode) error {
	return replaceFileAtomic(name, data, mode, true)
}

func replaceFileAtomic(name string, data []byte, mode os.FileMode, flush bool) error {
	dir := filepath.Dir(name)
	info, err := os.Stat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info != nil {
		mode = 0o600
	}
	temporaryName := filepath.Join(dir, ".tmp-"+randomUUID())
	temporary, err := os.OpenFile(temporaryName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer os.Remove(temporaryName)
	_, err = temporary.Write(data)
	if err == nil && info != nil {
		err = temporary.Chmod(info.Mode().Perm())
	}
	if err == nil && flush {
		err = syncFile(temporary)
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := svnio.Rename(temporaryName, name); err != nil {
		return fmt.Errorf("replace %s: %w", name, err)
	}
	return nil
}

func syncDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return syncFile(parent)
}

func trimSpace(data []byte) []byte {
	start, end := 0, len(data)
	for start < end && (data[start] == ' ' || data[start] == '\n' || data[start] == '\r' || data[start] == '\t') {
		start++
	}
	for end > start && (data[end-1] == ' ' || data[end-1] == '\n' || data[end-1] == '\r' || data[end-1] == '\t') {
		end--
	}
	return data[start:end]
}
