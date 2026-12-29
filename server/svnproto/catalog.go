package svnproto

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	minListFieldsParam         = 4
	minListGlobsParam          = 5
	inheritWordInherited       = "inherited"
	inheritWordNearestAncestor = "nearest-ancestor"
)

// serve.c: get_mergeinfo, mergeinfo_receiver.
func (c *connection) getMergeinfo(ctx context.Context, params []rasvn.Item) error {
	var items []rasvn.Item
	var rev svn.Revnum
	var word string
	var descendants bool
	if err := rasvn.ParseTuple(params, "l(?r)wb", &items, &rev, &word, &descendants); err != nil {
		return err
	}
	paths, err := stringsFrom(ctx, items, true)
	if err != nil {
		return err
	}
	inheritance := mergeinfo.InheritanceExplicit
	switch word {
	case inheritWordInherited:
		inheritance = mergeinfo.InheritanceInherited
	case inheritWordNearestAncestor:
		inheritance = mergeinfo.InheritanceNearestAncestor
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	catalog, err := c.session.GetMergeinfo(ctx, paths, rev, inheritance, descendants)
	if err != nil {
		return c.failure(c.historyError(ctx, err, rev, rev, ""))
	}
	result := make([]rasvn.Item, 0, len(catalog))
	for _, p := range slices.Sorted(maps.Keys(catalog)) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		result = append(result, rasvn.List(str(p), str(mergeinfo.String(catalog[p]))))
	}
	return c.reply("w(l)", wireSuccess, result)
}

func inheritedItems(ctx context.Context, parents []ra.InheritedProps) ([]rasvn.Item, error) {
	inherited := make([]rasvn.Item, 0, len(parents))
	for _, parent := range parents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inherited = append(inherited, rasvn.List(str(parent.Path), rasvn.List(propItems(parent.Props)...)))
	}
	return inherited, nil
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
		return c.failure(svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("'%s' path not found", r.full)))
	}
	if err != nil {
		return c.readFailure(err, r.rev, r.full)
	}
	items, err := inheritedItems(ctx, parents)
	if err != nil {
		return err
	}
	return c.reply("w(l)", wireSuccess, items)
}

type listRequest struct {
	name   string
	rev    svn.Revnum
	depth  svn.Depth
	fields svn.DirentFields
	globs  []string
}

func parseList(ctx context.Context, params []rasvn.Item) (listRequest, error) {
	var r listRequest
	var word string
	var requested, patterns []rasvn.Item
	err := rasvn.ParseTuple(params, "c(?r)w?ll", &r.name, &r.rev, &word, &requested, &patterns)
	if err != nil {
		return r, err
	}
	r.name, err = readName(r.name)
	if err != nil {
		return r, err
	}
	r.fields, err = parseFields(requested)
	if err != nil {
		return r, err
	}
	if len(params) < minListFieldsParam {
		r.fields = svn.DirentAll
	}
	if len(params) >= minListGlobsParam {
		r.globs, err = stringsFrom(ctx, patterns, false)
	}
	r.depth, _ = svn.ParseDepth(word)
	return r, err
}

// serve.c: list, list_receiver.
func (c *connection) list(ctx context.Context, params []rasvn.Item) error {
	r, err := parseList(ctx, params)
	if err != nil {
		return err
	}
	full, err := c.fullPath(r.name)
	if err != nil {
		return err
	}
	if err = c.mustHaveAccess(ctx, full, false, false); err != nil {
		return err
	}
	var hasDateCache map[svn.Revnum]bool
	err = c.session.List(ctx, r.name, r.rev, r.globs, r.depth, r.fields, func(path string, entry *svn.Dirent) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		var dateStr string
		if entry != nil && r.fields&svn.DirentTime != 0 {
			if entry.Time.IsZero() && hasDateCache == nil {
				hasDateCache = make(map[svn.Revnum]bool)
			}
			var dErr error
			dateStr, dErr = c.formatParsedDirentDate(ctx, hasDateCache, *entry)
			if dErr != nil {
				return dErr
			}
		}
		return c.sendListEntryWithDate(path, entry, r.fields, dateStr)
	})
	if errors.Is(err, svn.ErrFSNoSuchRevision) {
		return c.readFailure(err, r.rev, full)
	}
	if errors.Is(err, svn.ErrReposBadArgs) {
		err = svn.NewError(svn.ErrReposBadArgs, fmt.Sprintf("Invalid depth '%d' in svn_repos_list", r.depth))
	}
	if errors.Is(err, svn.ErrFSNotFound) {
		err = svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("Path '%s' not found", full))
	}
	return c.done(err)
}

// sendListEntry masks each field separately, unlike get-dir.
func (c *connection) sendListEntry(path string, entry *svn.Dirent, fields svn.DirentFields) error {
	var dateStr string
	if entry != nil && fields&svn.DirentTime != 0 {
		if entry.Time.IsZero() {
			dateStr = epochDateString
		} else {
			dateStr = svn.FormatDate(entry.Time)
		}
	}
	return c.sendListEntryWithDate(path, entry, fields, dateStr)
}

func (c *connection) sendListEntryWithDate(path string, entry *svn.Dirent, fields svn.DirentFields, dateStr string) error {
	if entry == nil {
		return nil
	}
	kind := svn.NodeUnknown
	if fields&svn.DirentKind != 0 {
		kind = entry.Kind
	}
	if fields&^svn.DirentKind == 0 {
		var pair [2]rasvn.Item
		pair[0] = str(path)
		pair[1] = rasvn.Word(kind.String())
		return c.writer.Encode(rasvn.Item{Kind: rasvn.ListKind, List: pair[:]})
	}
	var opt [5]rasvn.Item
	var tuple [7]rasvn.Item
	tuple[0] = str(path)
	tuple[1] = rasvn.Word(kind.String())
	tuple[2] = rasvn.Item{Kind: rasvn.ListKind}
	tuple[3] = rasvn.Item{Kind: rasvn.ListKind}
	tuple[4] = rasvn.Item{Kind: rasvn.ListKind}
	tuple[5] = rasvn.Item{Kind: rasvn.ListKind}
	tuple[6] = rasvn.Item{Kind: rasvn.ListKind}
	if fields&svn.DirentSize != 0 {
		opt[0] = rasvn.Number(uint64(entry.Size)) //nolint:gosec // serve.c uses the same cast.
		tuple[2].List = opt[0:1]
	}
	if fields&svn.DirentHasProps != 0 {
		opt[1] = boolean(entry.HasProps)
		tuple[3].List = opt[1:2]
	}
	if fields&svn.DirentCreatedRev != 0 {
		opt[2] = rasvn.Number(uint64(entry.CreatedRev)) //nolint:gosec // serve.c uses the same cast.
		tuple[4].List = opt[2:3]
	}
	if fields&svn.DirentTime != 0 {
		opt[3] = str(dateStr)
		tuple[5].List = opt[3:4]
	}
	if fields&svn.DirentLastAuthor != 0 && entry.LastAuthor != "" {
		opt[4] = str(entry.LastAuthor)
		tuple[6].List = opt[4:5]
	}
	return c.writer.Encode(rasvn.Item{Kind: rasvn.ListKind, List: tuple[:]})
}

// serve.c: write_lock, get_lock, get_locks.
func lockItem(lock *svn.Lock) rasvn.Item {
	if lock == nil {
		return rasvn.List()
	}
	var comment, expires []rasvn.Item
	hasComment := lock.Comment != ""
	hasExpiry := !lock.ExpirationDate.IsZero()
	if hasComment || hasExpiry {
		var opt [2]rasvn.Item
		if hasComment {
			opt[0] = str(lock.Comment)
			comment = opt[0:1]
		}
		if hasExpiry {
			opt[1] = str(svn.FormatDate(lock.ExpirationDate))
			expires = opt[1:2]
		}
	}
	return rasvn.List(
		str(lock.Path),
		str(lock.Token),
		str(lock.Owner),
		rasvn.Item{Kind: rasvn.ListKind, List: comment},
		str(svn.FormatDate(lock.CreationDate)),
		rasvn.Item{Kind: rasvn.ListKind, List: expires},
	)
}

func (c *connection) getLock(ctx context.Context, params []rasvn.Item) error {
	var name string
	if err := rasvn.ParseTuple(params, "c", &name); err != nil {
		return err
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
		return c.reply("w(())", wireSuccess)
	}
	return c.reply("w((l))", wireSuccess, lockItem(lock).List)
}

func (c *connection) getLocks(ctx context.Context, params []rasvn.Item) error {
	var name, word string
	if err := rasvn.ParseTuple(params, "c?(?w)", &name, &word); err != nil {
		return err
	}
	depth := svn.DepthInfinity
	if word != "" {
		// serve.c:get_locks only accepts depths >= DepthEmpty (empty, files, immediates, infinity).
		parsed, parseErr := svn.ParseDepth(word)
		if parseErr != nil || parsed < svn.DepthEmpty {
			return c.failure(svn.NewError(svn.ErrIncorrectParams, "Invalid 'depth' specified in get-locks request"))
		}
		depth = parsed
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
	result := make([]rasvn.Item, 0, len(locks))
	for _, p := range slices.Sorted(maps.Keys(locks)) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if locks[p] == nil {
			continue
		}
		result = append(result, lockItem(locks[p]))
	}
	return c.reply("w(l)", wireSuccess, result)
}
