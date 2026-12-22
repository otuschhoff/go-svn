package wc

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// libsvn_client/add.c: config rules first, then inherited rules from root to parent.
func (db *Database) inheritedAutoProps(ctx context.Context, rel string, dest svn.Props, config map[string]string) error {
	var sources [][]byte
	for p := svnpath.RelpathDirname(rel); ; p = svnpath.RelpathDirname(p) {
		info, err := db.Info(ctx, filepath.Join(db.wcRoot, filepath.FromSlash(p)))
		if err != nil {
			return err
		}
		sources = append(sources, info.WorkingProperties[props.AutoProps])
		if p == "" || db.isSwitched(ctx, info) {
			cached, err := db.InheritedPropList(ctx, info.Path)
			if err != nil {
				return err
			}
			for _, item := range slices.Backward(cached) {
				sources = append(sources, item.Properties[props.AutoProps])
			}
			break
		}
	}
	slices.Reverse(sources)
	return ApplyAutoProps(rel, dest, config, sources)
}

// ApplyAutoProps applies config rules then svn:auto-props values, root first.
func ApplyAutoProps(rel string, dest svn.Props, config map[string]string, sources [][]byte) error {
	base := strings.ToLower(path.Base(rel))
	for pattern, rules := range config {
		if err := applyAutoPropRules(dest, base, pattern, rules); err != nil {
			return err
		}
	}
	for i := range sources {
		for _, line := range strings.Split(string(sources[i]), "\n") {
			if pattern, rules, ok := strings.Cut(line, "="); ok {
				if err := applyAutoPropRules(dest, base, pattern, rules); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func applyAutoPropRules(dest svn.Props, base, pattern, rules string) error {
	if ok, _ := path.Match(strings.ToLower(strings.TrimSpace(pattern)), base); !ok {
		return nil
	}
	for _, rule := range strings.Split(strings.ReplaceAll(rules, ";;", "\x00"), ";") {
		name, value, _ := strings.Cut(rule, "=")
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		value = strings.ReplaceAll(strings.TrimSpace(value), "\x00", ";")
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		canonical, err := props.Canonicalize(name, []byte(value), svn.NodeFile)
		if err != nil {
			return errctx.Wrap("canonicalize automatic property", err)
		}
		dest[name] = canonical
	}
	return nil
}
