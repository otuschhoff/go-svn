package client

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

// As in libsvn_diff/parse-diff.c, keep the original diff lines for rejects,
// and separate original/modified views for forward and reverse matching.
type patchHunk struct {
	start, next, leading, trailing, penalty int
	old, new                                []string
	raw                                     string
}

func (h patchHunk) header(prop string) string {
	m := "@@"
	if prop != "" {
		m = "##"
	}
	return fmt.Sprintf("%s -%d,%d +%d,%d %s", m, h.start, len(h.old), h.next, len(h.new), m)
}

type filePatch struct {
	old, new, oldMode, newMode          string
	git, move, copy, undoCopy, add, del bool
	hunks                               map[string][]patchHunk
	binary                              []binaryBlock
}

func patchLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := make([]string, 0, strings.Count(s, "\n")+1)
	for len(s) > 0 {
		i := strings.IndexAny(s, "\r\n")
		if i < 0 {
			return append(lines, s)
		}
		i++
		if s[i-1] == '\r' && i < len(s) && s[i] == '\n' {
			i++
		}
		lines = append(lines, s[:i])
		s = s[i:]
	}
	return lines
}

func patchLinesReader(r io.Reader) ([]string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read patch stream: %w", err)
	}
	return patchLines(string(data)), nil
}
func noEOL(s string) string { return strings.TrimRight(s, "\r\n") }

var patchHeader = regexp.MustCompile(`^(@@|##) -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? (@@|##)`)

// hunkRanges parses start and length of both sides from a hunk header.
func hunkRanges(m []string) ([4]int, bool) {
	nums := [4]int{0, 1, 0, 1}
	for i, s := range m[2:6] {
		if s == "" {
			continue
		}
		n, err := strconv.ParseUint(s, 10, 31)
		if err != nil {
			return nums, false
		}
		nums[i] = int(n)
	}
	return nums, true
}

// hunkReader collects the lines of one hunk.
type hunkReader struct {
	patchHunk
	opts    PatchOptions
	nums    [4]int
	text    strings.Builder
	last    byte
	changed bool
}

func readPatchHunk(lines []string, m []string, o PatchOptions) (patchHunk, int) {
	nums, ok := hunkRanges(m)
	if !ok {
		return patchHunk{}, 0
	}
	h := &hunkReader{opts: o, nums: nums}
	i := 0
	for i < len(lines) && h.add(lines[i]) {
		i++
	}
	h.start, h.next = nums[0], nums[2]
	if o.ReverseDiff {
		h.start, h.next = h.next, h.start
		nums[1], nums[3] = nums[3], nums[1]
	}
	h.penalty = max(nums[1]-len(h.old), len(h.old)-nums[1], nums[3]-len(h.new), len(h.new)-nums[3])
	h.raw = h.text.String()
	return h.patchHunk, i
}

// add returns false if the line is not part of the hunk.
func (h *hunkReader) add(line string) bool {
	if line == "" {
		return false
	}
	if line[0] == '\\' && h.last != 0 {
		h.trimNewline()
		h.text.WriteString(line)
		return true
	}
	op, body, ok := h.split(line)
	if !ok {
		return false
	}
	if h.opts.ReverseDiff && op != ' ' {
		op = '+' + '-' - op
		line = string(op) + body
	}
	h.text.WriteString(line)
	h.last = op
	switch {
	case op != ' ':
		h.changed = true
		h.trailing = 0
	case h.changed:
		h.trailing++
	default:
		h.leading++
	}
	if op != '+' {
		h.old = append(h.old, body)
	}
	if op != '-' {
		h.new = append(h.new, body)
	}
	return true
}

// trimNewline handles "\ No newline at end of file" for the previous line.
func (h *hunkReader) trimNewline() {
	if j := len(h.old) - 1; h.last != '+' && j >= 0 {
		h.old[j] = noEOL(h.old[j])
	}
	if j := len(h.new) - 1; h.last != '-' && j >= 0 {
		h.new[j] = noEOL(h.new[j])
	}
}

// split returns the operation and text of a line, or false after the hunk.
func (h *hunkReader) split(line string) (byte, string, bool) {
	oldCount, newCount := len(h.old), len(h.new)
	if h.opts.ReverseDiff {
		oldCount, newCount = newCount, oldCount
	}
	oldDone, newDone := oldCount >= h.nums[1], newCount >= h.nums[3]
	op := line[0]
	if op != ' ' && op != '-' && op != '+' {
		if oldDone || newDone || (!h.opts.IgnoreWhitespace && noEOL(line) != "") || strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "##") {
			return 0, "", false
		}
		return ' ', line, true
	}
	if (oldDone && strings.HasPrefix(line, "--")) || (newDone && strings.HasPrefix(line, "++")) {
		return 0, "", false
	}
	body := line[1:]
	if noEOL(line) == line {
		body += "\n"
	}
	return op, body, true
}

// parse_pretty_mergeinfo_line: the localized verb is not part of the
// merge source. Only literal ## property diffs can be installed by patch.c.
func prettyMergeinfo(line string) bool {
	slash, colon := strings.IndexByte(line, '/'), strings.LastIndex(line, ":r")
	if slash < 1 || colon < slash || line[0] != ' ' {
		return false
	}
	revs := strings.Fields(line[colon+2:])
	if len(revs) == 0 {
		return false
	}
	_, err := mergeinfo.Parse(line[slash:colon+1] + revs[0])
	return err == nil
}

func symlinkMode(mode string) bool {
	return len(mode) == 6 && strings.HasPrefix(mode, "120")
}

func parsePatch(data string, o PatchOptions) ([]filePatch, error) {
	return parsePatchLines(patchLines(data), o)
}

func parsePatchReader(r io.Reader, o PatchOptions) ([]filePatch, error) {
	lines, err := patchLinesReader(r)
	if err != nil {
		return nil, err
	}
	return parsePatchLines(lines, o)
}

type patchParser struct {
	lines  []string
	opts   PatchOptions
	out    []filePatch
	cur    *filePatch
	prop   string
	paired bool
}

func (pp *patchParser) begin(a, b string, git bool) {
	pp.out = append(pp.out, filePatch{old: a, new: b, git: git, hunks: make(map[string][]patchHunk)})
	pp.cur = &pp.out[len(pp.out)-1]
	pp.prop = ""
	pp.paired = false
}

func parsePatchLines(lines []string, o PatchOptions) ([]filePatch, error) {
	pp := patchParser{lines: lines, opts: o}
	for i := 0; i < len(lines); i++ {
		nextIdx, err := pp.parseLine(i)
		if err != nil {
			return nil, err
		}
		i = nextIdx
	}
	for i := range pp.out {
		if err := finalizeFilePatch(&pp.out[i], o); err != nil {
			return nil, err
		}
	}
	return pp.out, nil
}

func (pp *patchParser) parseLine(i int) (int, error) {
	line := noEOL(pp.lines[i])
	key, val, _ := strings.Cut(line, " ")
	switch {
	case strings.HasPrefix(line, "Index: "):
		pp.cur = nil
		return i, nil
	case strings.HasPrefix(line, "diff --git a/"):
		if a, b, ok := strings.Cut(line[13:], " b/"); ok {
			pp.begin(a, b, true)
		}
		return i, nil
	case strings.HasPrefix(line, "--- ") && i+1 < len(pp.lines) && strings.HasPrefix(pp.lines[i+1], "+++ "):
		pp.openUnifiedHeader(val, pp.lines[i+1])
		return i + 1, nil
	case strings.HasPrefix(line, "Property changes on: "):
		if pp.cur == nil || pp.prop != "" {
			name := strings.TrimPrefix(line, "Property changes on: ")
			pp.begin(name, name, false)
		}
		pp.prop = ""
		return i, nil
	case pp.cur == nil:
		return i, nil
	case key == "Added:" || key == "Modified:" || key == "Deleted:":
		pp.prop = strings.TrimSpace(val)
		return i, nil
	case strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "##"):
		return pp.parseHunkAt(i, line)
	case !pp.cur.git:
		return i, nil
	default:
		return pp.parseGitLine(i, line, key, val)
	}
}

func (pp *patchParser) openUnifiedHeader(oldVal, nextLine string) {
	a, _, _ := strings.Cut(oldVal, "\t")
	b, _, _ := strings.Cut(noEOL(nextLine[4:]), "\t")
	if pp.cur == nil || !pp.cur.git || pp.paired {
		pp.begin(a, b, false)
	} else if !pp.cur.move && !pp.cur.copy {
		pp.cur.old = strings.TrimPrefix(a, "a/")
		pp.cur.new = strings.TrimPrefix(b, "b/")
	}
	pp.paired = true
}

func (pp *patchParser) parseHunkAt(i int, line string) (int, error) {
	m := patchHeader.FindStringSubmatch(line)
	if m == nil || m[1] != m[6] {
		if pp.cur.del || pp.cur.add || pp.cur.move || pp.cur.copy {
			return i, fmt.Errorf("invalid patch hunk header: %s", line)
		}
		return i, nil
	}
	if m[1] == "@@" {
		pp.prop = ""
	} else if pp.prop == "" {
		return i, nil
	}
	// Apache parses pretty-printed mergeinfo separately, not as literal property text.
	if pp.prop == props.Mergeinfo && i+1 < len(pp.lines) && prettyMergeinfo(pp.lines[i+1]) {
		return i, nil
	}
	h, n := readPatchHunk(pp.lines[i+1:], m, pp.opts)
	if n > 0 {
		pp.cur.hunks[pp.prop] = append(pp.cur.hunks[pp.prop], h)
		i += n
	}
	return i, nil
}

func (pp *patchParser) parseGitLine(i int, line, key, val string) (int, error) {
	switch {
	case line == "GIT binary patch":
		return pp.parseGitBinary(i)
	case strings.HasPrefix(val, "from ") && (key == "rename" || key == "copy"):
		pp.cur.old = trimCopyRev(val[5:], key == "copy")
		pp.cur.move = key == "rename"
		pp.cur.copy = key == "copy"
	case strings.HasPrefix(val, "to ") && (key == "rename" || key == "copy"):
		pp.cur.new = val[3:]
	case strings.HasPrefix(line, "new file mode "):
		pp.cur.add, pp.cur.newMode = true, line[14:]
	case strings.HasPrefix(line, "deleted file mode "):
		pp.cur.del, pp.cur.oldMode = true, line[18:]
	case strings.HasPrefix(line, "old mode "):
		pp.cur.oldMode = line[9:]
	case strings.HasPrefix(line, "new mode "):
		pp.cur.newMode = line[9:]
	case key == "index":
		if fields := strings.Fields(val); len(fields) == 2 && pp.cur.oldMode == "" {
			pp.cur.oldMode, pp.cur.newMode = fields[1], fields[1]
		}
	}
	return i, nil
}

func trimCopyRev(raw string, isCopy bool) string {
	if !isCopy {
		return raw
	}
	if at := strings.LastIndexByte(raw, '@'); at >= 0 {
		if _, err := strconv.ParseUint(raw[at+1:], 10, 64); err == nil {
			return raw[:at]
		}
	}
	return raw
}

func (pp *patchParser) parseGitBinary(i int) (int, error) {
	if len(pp.cur.binary) > 0 || len(pp.cur.hunks[""]) > 0 {
		return i, errPatchBinary
	}
	for range 2 {
		i++
		block, n, err := readBinaryBlock(pp.lines[i:])
		if err != nil {
			return i, err
		}
		pp.cur.binary = append(pp.cur.binary, block)
		i += n
		if len(pp.cur.binary) == 2 {
			return i - 1, nil
		}
		if i >= len(pp.lines) || noEOL(pp.lines[i]) != "" {
			return i, errors.New("missing reverse binary patch")
		}
	}
	return i, nil
}

func finalizeFilePatch(p *filePatch, o PatchOptions) error {
	if len(p.binary) > 0 && len(p.hunks[""]) > 0 {
		return errPatchBinary
	}
	p.add = p.add || p.old == "/dev/null"
	p.del = p.del || p.new == "/dev/null"
	if o.ReverseDiff {
		applyReverseFilePatch(p)
	}
	for _, name := range []string{props.Special, props.Executable} {
		if err := synthesizeModeHunk(p, name); err != nil {
			return err
		}
	}
	return nil
}

func applyReverseFilePatch(p *filePatch) {
	p.old, p.new = p.new, p.old
	p.oldMode, p.newMode = p.newMode, p.oldMode
	p.add, p.del = p.del, p.add
	if len(p.binary) == 2 {
		p.binary[0], p.binary[1] = p.binary[1], p.binary[0]
	}
	if p.copy {
		p.undoCopy = true
		p.copy = false
		p.del = true
		p.new = "/dev/null"
	}
}

func synthesizeModeHunk(p *filePatch, name string) error {
	oldSet, newSet := symlinkMode(p.oldMode), symlinkMode(p.newMode)
	if name == props.Executable {
		oldSet, newSet = strings.HasSuffix(p.oldMode, "755"), strings.HasSuffix(p.newMode, "755")
	}
	if oldSet == newSet {
		return nil
	}
	if hs := p.hunks[name]; len(hs) > 0 {
		if newSet != (hs[0].next != 0) {
			return svn.NewError(svn.ErrInvalidInput, fmt.Sprintf("Invalid patch: specifies contradicting mode changes and %s changes (for '%s')", name, p.target()))
		}
		return nil
	}
	h := patchHunk{next: 1, new: []string{"*"}}
	if oldSet {
		h = patchHunk{start: 1, old: []string{"*"}}
	}
	p.hunks[name] = []patchHunk{h}
	return nil
}
