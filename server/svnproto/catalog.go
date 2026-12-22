package svnproto

import (
	"context"
	"errors"
	"fmt"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

// serve.c: get_mergeinfo, mergeinfo_receiver.
func (c *connection) getMergeinfo(ctx context.Context, params []rasvn.Item) error {
	var items []rasvn.Item
	var rev svn.Revnum
	var word string
	var descendants bool
	if err := rasvn.ParseTuple(params, "l(?r)wb", &items, &rev, &word, &descendants); err != nil {
		return errctx.Wrap("parse get-mergeinfo", err)
	}
	paths, err := stringsFrom(items, true)
	if err != nil {
		return err
	}
	inheritance := mergeinfo.InheritanceExplicit
	switch word {
	case "inherited":
		inheritance = mergeinfo.InheritanceInherited
	case "nearest-ancestor":
		inheritance = mergeinfo.InheritanceNearestAncestor
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	catalog, err := c.session.GetMergeinfo(ctx, paths, rev, inheritance, descendants)
	if err != nil {
		return c.failure(c.historyError(ctx, err, rev, rev, ""))
	}
	var result []rasvn.Item
	for path, info := range catalog {
		result = append(result, rasvn.List(str(path), str(mergeinfo.String(info))))
	}
	return c.reply("w(l)", "success", result)
}

func inheritedItems(parents []ra.InheritedProps) []rasvn.Item {
	var inherited []rasvn.Item
	for _, parent := range parents {
		inherited = append(inherited, rasvn.List(str(parent.Path), rasvn.List(propItems(parent.Props)...)))
	}
	return inherited
}

// serve.c: get_inherited_props.
func (c *connection) getInheritedProps(ctx context.Context, params []rasvn.Item) error {
	r, err := c.readPath(ctx, params, svn.NodeNone)
	if err != nil {
		return err
	}
	// serve.c opens the revision root directly, without substituting HEAD.
	if !r.rev.IsValid() {
		return c.failure(svn.NewError(svn.ErrFSNoSuchRevision, "Invalid revision number '-1'"))
	}
	parents, err := c.session.GetInheritedProps(ctx, r.name, r.rev)
	if errors.Is(err, svn.ErrFSNotFound) || errors.Is(err, svn.ErrFSNotDirectory) {
		return c.failure(pathNotFound(r.full))
	}
	if err != nil {
		return c.readFailure(err, r.rev, r.full)
	}
	return c.reply("w(l)", "success", inheritedItems(parents))
}

func pathNotFound(full string) error {
	return &svn.Error{Code: svn.ErrFSNotFound, Message: fmt.Sprintf("'%s' path not found", full)}
}

// serve.c: list, list_receiver. Unlike get-dir, list masks each field separately.
func (c *connection) list(ctx context.Context, params []rasvn.Item) error {
	var name, word string
	var rev svn.Revnum
	var requested, patterns []rasvn.Item
	if err := rasvn.ParseTuple(params, "c(?r)w?ll", &name, &rev, &word, &requested, &patterns); err != nil {
		return errctx.Wrap("parse list", err)
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	fields, err := parseFields(requested)
	if err != nil {
		return err
	}
	if len(params) < 4 {
		fields = svn.DirentAll
	}
	var globs []string
	if len(params) >= 5 {
		globs, err = stringsFrom(patterns, false)
		if err != nil {
			return err
		}
	}
	depth, _ := svn.ParseDepth(word)
	full, err := c.fullPath(name)
	if err != nil {
		return err
	}
	if err = c.mustHaveAccess(ctx, full, false, false); err != nil {
		return err
	}
	err = c.session.List(ctx, name, rev, globs, depth, fields, func(path string, entry *svn.Dirent) error {
		return c.listEntry(path, entry, fields)
	})
	if errors.Is(err, svn.ErrFSNoSuchRevision) {
		return c.readFailure(err, rev, full)
	}
	if errors.Is(err, svn.ErrReposBadArgs) {
		err = svn.NewError(svn.ErrReposBadArgs, fmt.Sprintf("Invalid depth '%d' in svn_repos_list", depth))
	}
	if errors.Is(err, svn.ErrFSNotFound) {
		err = svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("Path '%s' not found", full))
	}
	return c.done(err)
}

func (c *connection) listEntry(path string, entry *svn.Dirent, fields svn.DirentFields) error {
	kind := svn.NodeUnknown
	if fields&svn.DirentKind != 0 {
		kind = entry.Kind
	}
	if fields&^svn.DirentKind == 0 {
		return errctx.Wrap("write list entry", c.writer.WriteTuple("cw", path, kind.String()))
	}
	var size, props, created, date, author []rasvn.Item
	if fields&svn.DirentSize != 0 {
		size = []rasvn.Item{wireNumber(entry.Size)}
	}
	if fields&svn.DirentHasProps != 0 {
		props = []rasvn.Item{boolean(entry.HasProps)}
	}
	if fields&svn.DirentCreatedRev != 0 {
		created = []rasvn.Item{wireNumber(int64(entry.CreatedRev))}
	}
	if fields&svn.DirentTime != 0 {
		date = []rasvn.Item{str(svn.FormatDate(entry.Time))}
	}
	if fields&svn.DirentLastAuthor != 0 && entry.LastAuthor != "" {
		author = []rasvn.Item{str(entry.LastAuthor)}
	}
	return errctx.Wrap("write list fields", c.writer.WriteTuple("cwlllll", path, kind.String(), size, props, created, date, author))
}

// serve.c: write_lock, get_lock, get_locks.
func lockItem(lock *svn.Lock) rasvn.Item {
	comment, expires := rasvn.List(), rasvn.List()
	if lock.Comment != "" {
		comment = rasvn.List(str(lock.Comment))
	}
	if !lock.ExpirationDate.IsZero() {
		expires = rasvn.List(str(svn.FormatDate(lock.ExpirationDate)))
	}
	return rasvn.List(str(lock.Path), str(lock.Token), str(lock.Owner), comment, str(svn.FormatDate(lock.CreationDate)), expires)
}

func (c *connection) getLock(ctx context.Context, params []rasvn.Item) error {
	var name string
	if err := rasvn.ParseTuple(params, "c", &name); err != nil {
		return errctx.Wrap("parse get-lock", err)
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	full, err := c.fullPath(name)
	if err != nil {
		return err
	}
	if err = c.mustHaveAccess(ctx, full, false, false); err != nil {
		return err
	}
	lock, err := c.session.GetLock(ctx, name)
	if err != nil {
		return c.failure(err)
	}
	if lock == nil {
		return c.reply("w(())", "success")
	}
	return c.reply("w((l))", "success", lockItem(lock).List)
}

func (c *connection) getLocks(ctx context.Context, params []rasvn.Item) error {
	var name, word string
	if err := rasvn.ParseTuple(params, "c?(?w)", &name, &word); err != nil {
		return errctx.Wrap("parse get-locks", err)
	}
	depth := svn.DepthInfinity
	if word != "" {
		depth, _ = svn.ParseDepth(word)
		if depth < svn.DepthEmpty {
			return c.failure(svn.NewError(svn.ErrIncorrectParams, "Invalid 'depth' specified in get-locks request"))
		}
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	locks, err := c.session.GetLocks(ctx, name, depth)
	if err != nil {
		return c.failure(err)
	}
	var result []rasvn.Item
	for _, lock := range locks {
		result = append(result, lockItem(lock))
	}
	return c.reply("w(l)", "success", result)
}
