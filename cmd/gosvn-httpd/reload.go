package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
)

func readBoundedRawFile(filePath string) ([]byte, error) {
	f, err := os.Open(filePath) //nolint:gosec // operator-configured server file path
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat: %w", statErr)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("is not a regular file")
	}
	if info.Size() > maxHTTPDConfigBytes {
		_ = f.Close()
		return nil, fmt.Errorf("exceeds %d byte limit", maxHTTPDConfigBytes)
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxHTTPDConfigBytes+1))
	closeErr := f.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close: %w", closeErr)
	}
	if len(data) > maxHTTPDConfigBytes {
		return nil, fmt.Errorf("exceeds %d byte limit", maxHTTPDConfigBytes)
	}
	return data, nil
}

func isAPRSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\v', '\f':
		return true
	default:
		return false
	}
}

func trimAPRSpace(b []byte) []byte {
	start := 0
	for start < len(b) && isAPRSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isAPRSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func hasContinuationLineEnd(raw []byte) bool {
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		return false
	}
	raw = raw[:len(raw)-1]
	if len(raw) > 0 && raw[len(raw)-1] == '\r' {
		raw = raw[:len(raw)-1]
	}
	return len(raw) > 0 && raw[len(raw)-1] == '\\'
}

// parseApacheGroupBytes parses an Apache mod_authz_groupfile AuthGroupFile per
// httpd's ap_varbuf_cfg_getline / ap_getword / ap_getword_conf rules
// (server/util.c, modules/aaa/mod_authz_groupfile.c):
//   - physical lines are accumulated into a single reusable continuation buffer
//     and inspected after appending (so e.g. "al\\" + "\n" + "\n" + "ice"
//     consumes the second '\' on the blank line to form "alice", while EOF
//     without LF preserves a trailing '\');
//   - completed logical lines are parsed immediately without retaining all
//     lines in memory, filtering '#' comments and empty lines after folding;
//   - tokens support '...' and "..." quoting and unescape only '\\' and the
//     active quote character (preserving e.g. "DOMAIN\alice");
//   - NUL bytes are rejected.
func parseApacheGroupBytes(data []byte) (map[string]map[string]struct{}, int, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, 0, errors.New("NUL byte in group file")
	}
	parsed := make(map[string]map[string]struct{})
	cost := groupEntryBaseCost + len(data)
	var current []byte
	for raw := range bytes.Lines(data) {
		if len(current) == 0 && !hasContinuationLineEnd(raw) {
			cost += addApacheGroupLine(parsed, raw)
			continue
		}
		current = append(current, raw...)
		if len(current) > 0 && current[len(current)-1] == '\n' {
			current = current[:len(current)-1]
			if len(current) > 0 && current[len(current)-1] == '\r' {
				current = current[:len(current)-1]
			}
			if len(current) > 0 && current[len(current)-1] == '\\' {
				current = current[:len(current)-1]
				continue
			}
		}
		cost += addApacheGroupLine(parsed, current)
		current = current[:0]
	}
	if len(current) > 0 {
		cost += addApacheGroupLine(parsed, current)
	}
	return parsed, min(cost, maxGroupCacheBudget), nil
}

func addApacheGroupLine(parsed map[string]map[string]struct{}, line []byte) int {
	trimmed := trimAPRSpace(line)
	if len(trimmed) == 0 || trimmed[0] == '#' {
		return 0
	}
	colon := bytes.IndexByte(trimmed, ':')
	if colon <= 0 {
		return 0
	}
	key := string(trimAPRSpace(trimmed[:colon]))
	if key == "" {
		return 0
	}
	for colon < len(trimmed) && trimmed[colon] == ':' {
		colon++
	}
	rest := trimmed[colon:]
	set := parsed[key]
	addedCost := 0
	if set == nil {
		set = make(map[string]struct{})
		parsed[key] = set
		addedCost += groupMapEntryCost + len(key)
	}
	if bytes.IndexByte(rest, '"') < 0 && bytes.IndexByte(rest, '\'') < 0 && bytes.IndexByte(rest, '\\') < 0 {
		for len(rest) > 0 {
			tok, tail := nextSimpleField(rest)
			rest = tail
			if tok != "" {
				set[tok] = struct{}{}
				addedCost += groupMemberCost
			}
		}
		return addedCost
	}
	for len(rest) > 0 {
		tok, tail := nextApacheGroupToken(rest)
		rest = tail
		if tok != "" {
			set[tok] = struct{}{}
			addedCost += groupMemberCost
		}
	}
	return addedCost
}

func nextSimpleField(s []byte) (string, []byte) {
	i := 0
	for i < len(s) && isAPRSpace(s[i]) {
		i++
	}
	s = s[i:]
	end := 0
	for end < len(s) && !isAPRSpace(s[end]) {
		end++
	}
	return string(s[:end]), s[end:]
}

func apacheSubstringConf(span []byte, quote byte) string {
	if bytes.IndexByte(span, '\\') < 0 {
		return string(span)
	}
	out := make([]byte, 0, len(span))
	for i := 0; i < len(span); i++ {
		if span[i] == '\\' && i+1 < len(span) && (span[i+1] == '\\' || (quote != 0 && span[i+1] == quote)) {
			i++
		}
		out = append(out, span[i])
	}
	return string(out)
}

// nextApacheGroupToken extracts one ap_getword_conf token from s (server/util.c:805-860).
func nextApacheGroupToken(s []byte) (string, []byte) {
	i := 0
	for i < len(s) && isAPRSpace(s[i]) {
		i++
	}
	s = s[i:]
	if len(s) == 0 {
		return "", nil
	}
	if quote := s[0]; quote == '"' || quote == '\'' {
		strend := 1
		for strend < len(s) && s[strend] != quote {
			if s[strend] == '\\' && strend+1 < len(s) && (s[strend+1] == quote || s[strend+1] == '\\') {
				strend += 2
			} else {
				strend++
			}
		}
		tok := apacheSubstringConf(s[1:strend], quote)
		if strend < len(s) && s[strend] == quote {
			strend++
		}
		return tok, s[strend:]
	}
	strend := 0
	for strend < len(s) && !isAPRSpace(s[strend]) {
		strend++
	}
	return apacheSubstringConf(s[:strend], 0), s[strend:]
}
