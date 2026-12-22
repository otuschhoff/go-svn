package svnsync

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// sync.c (1.15.0): normalize_string. Only svn:* properties are text.
func (o *operation) normalize(v []byte, count *int) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	switch strings.ToUpper(o.SourcePropEncoding) {
	case "", "UTF-8", "UTF8":
		if !utf8.Valid(v) {
			return nil, fmt.Errorf("invalid UTF-8 property value")
		}
	case "ISO-8859-1", "ISO-8859-3":
		latin3 := strings.HasSuffix(o.SourcePropEncoding, "3")
		table := []rune("\u00a0Ħ˘£¤�Ĥ§¨İŞĞĴ\u00ad�Ż°ħ²³´µĥ·¸ışğĵ½�żÀÁÂ�ÄĊĈÇÈÉÊËÌÍÎÏ�ÑÒÓÔĠÖ×ĜÙÚÛÜŬŜßàáâ�äċĉçèéêëìíîï�ñòóôġö÷ĝùúûüŭŝ˙")
		out := make([]byte, 0, len(v))
		for _, b := range v {
			r := rune(b)
			if latin3 && b >= 160 {
				r = table[b-160]
				if r == utf8.RuneError {
					return nil, fmt.Errorf("undefined ISO-8859-3 byte %#x", b)
				}
			}
			out = utf8.AppendRune(out, r)
		}
		v = out
	default:
		return nil, fmt.Errorf("unsupported source property encoding %q", o.SourcePropEncoding)
	}
	if bytes.Contains(v, []byte{'\r'}) {
		*count++
		v = bytes.ReplaceAll(v, []byte("\r\n"), []byte("\n"))
		v = bytes.ReplaceAll(v, []byte("\r"), []byte("\n"))
	}
	return v, nil
}

// sync.c: remove_r0_mergeinfo. Preserve the spelling of all other ranges.
func removeR0(v []byte) ([]byte, error) {
	var lines []string
	for line := range strings.SplitSeq(string(v), "\n") {
		if line == "" {
			continue
		}
		i := strings.LastIndexByte(line, ':')
		if i < 0 {
			return nil, fmt.Errorf("%w: Missing colon in svn:mergeinfo property", svn.ErrMergeinfoParseError)
		}
		r := line[i+1:]
		switch {
		case r == "0", r == "0*":
			continue
		case strings.HasPrefix(r, "0*,"):
			r = r[3:]
		case strings.HasPrefix(r, "0,"):
			r = r[2:]
		case r == "0-1", strings.HasPrefix(r, "0-1*"), strings.HasPrefix(r, "0-1,"):
			r = r[2:]
		case strings.HasPrefix(r, "0-"):
			r = "1" + r[1:]
		}
		if r != "" {
			lines = append(lines, line[:i+1]+r)
		}
	}
	return []byte(strings.Join(lines, "\n")), nil
}

// svnsync.c: filter_props and the complementary commit/post-commit filters.
func filter(props svn.Props, custom, commit bool) svn.Props {
	out := svn.Props{}
	for k, v := range props {
		atCommit := k == "svn:log" || custom && k != "svn:author" && k != "svn:date" && !strings.HasPrefix(k, prefix)
		if atCommit == commit {
			out[k] = v
		}
	}
	return out
}

// sync.c: svnsync_normalize_revprops. A present zero-length value isn't a deletion.
func (o *operation) normalizeRevProps(p svn.Props) error {
	for k, v := range p {
		if v == nil {
			v = []byte{}
		}
		if svn.IsSVNProp(k) {
			var err error
			v, err = o.normalize(v, &o.normalizedRev)
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		}
		p[k] = v
	}
	return nil
}

// svnsync.c: write_revprops, remove_props_not_in_source. A nil source means
// initialize: don't remove pre-existing properties on the destination.
func (o *operation) writeProps(r svn.Revnum, write, source svn.Props, skip bool) error {
	if err := o.normalizeRevProps(write); err != nil {
		return err
	}
	var existing svn.Props
	if source != nil {
		var err error
		existing, err = o.Destination.RevProps(o.ctx, r)
		if err != nil {
			return errctx.Wrap("read destination revision properties", err)
		}
	}
	for k, v := range write {
		if strings.HasPrefix(k, prefix) {
			continue
		}
		if old, ok := existing[k]; skip && ok && bytes.Equal(old, v) {
			continue
		}
		if err := o.Destination.ChangeRevProp(o.ctx, r, k, v, nil, true); err != nil {
			return errctx.Wrap("write destination revision property", err)
		}
	}
	return o.removeMissingProps(r, existing, source)
}

func (o *operation) removeMissingProps(r svn.Revnum, existing, source svn.Props) error {
	for k := range existing {
		if _, ok := source[k]; ok || r == 0 && strings.HasPrefix(k, prefix) {
			continue
		}
		if err := o.Destination.ChangeRevProp(o.ctx, r, k, nil, nil, true); err != nil {
			return errctx.Wrap("delete obsolete revision property", err)
		}
	}
	return nil
}

func (o *operation) copyProps(r svn.Revnum, sync bool) error {
	props, err := o.Source.RevProps(o.ctx, r)
	if err != nil {
		return errctx.Wrap("read source revision properties", err)
	}
	var source svn.Props
	if sync {
		source = props
		if source == nil {
			source = svn.Props{}
		}
	}
	if err = o.writeProps(r, props.Clone(), source, o.SkipUnchanged); err != nil {
		return err
	}
	o.copied(r, props)
	return nil
}

func (o *operation) copied(r svn.Revnum, props svn.Props) {
	suffix := ""
	for k := range props {
		if strings.HasPrefix(k, prefix) {
			suffix = " (svn:sync-* properties skipped)"
			break
		}
	}
	o.notify("Copied properties for revision %d%s.\n", r, suffix)
}
