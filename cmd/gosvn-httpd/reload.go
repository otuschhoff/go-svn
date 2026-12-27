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

// parseApacheGroupBytes parses an Apache mod_authz_groupfile AuthGroupFile per
// httpd's ap_cfg_getline / ap_getword_conf rules: '#' comment lines, trailing
// '\' line continuations, multiple lines merging into the same group,
// whitespace-delimited and double-quoted member tokens, and NUL-byte rejection.
func parseApacheGroupBytes(data []byte) (map[string]map[string]struct{}, int, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, 0, errors.New("NUL byte in group file")
	}
	parsed := make(map[string]map[string]struct{})
	cost := groupEntryBaseCost + len(data)
	if bytes.IndexByte(data, '\\') < 0 {
		for line := range bytes.Lines(data) {
			cost += addApacheGroupLine(parsed, line)
		}
		return parsed, min(cost, maxGroupCacheBudget), nil
	}
	for _, line := range foldGroupContinuations(data) {
		cost += addApacheGroupLine(parsed, line)
	}
	return parsed, min(cost, maxGroupCacheBudget), nil
}

func foldGroupContinuations(data []byte) [][]byte {
	var logical [][]byte
	var current []byte
	for raw := range bytes.Lines(data) {
		line := bytes.TrimRight(raw, "\r\n")
		if len(current) == 0 {
			trimmedLead := bytes.TrimLeft(line, " \t")
			if len(trimmedLead) == 0 || trimmedLead[0] == '#' {
				continue
			}
		}
		continued := hasTrailingUnescapedBackslash(line)
		if continued {
			line = line[:len(line)-1]
		}
		if len(current) > 0 {
			current = append(current, ' ')
		}
		current = append(current, line...)
		if !continued {
			logical = append(logical, current)
			current = nil
		}
	}
	if len(current) > 0 {
		logical = append(logical, current)
	}
	return logical
}

func hasTrailingUnescapedBackslash(line []byte) bool {
	count := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

func addApacheGroupLine(parsed map[string]map[string]struct{}, line []byte) int {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] == '#' {
		return 0
	}
	colon := bytes.IndexByte(trimmed, ':')
	if colon <= 0 {
		return 0
	}
	key := string(bytes.TrimSpace(trimmed[:colon]))
	if key == "" {
		return 0
	}
	rest := trimmed[colon+1:]
	set := parsed[key]
	addedCost := 0
	if set == nil {
		set = make(map[string]struct{})
		parsed[key] = set
		addedCost += groupMapEntryCost + len(key)
	}
	if bytes.IndexByte(rest, '"') < 0 && bytes.IndexByte(rest, '\\') < 0 {
		for u := range bytes.FieldsSeq(rest) {
			set[string(u)] = struct{}{}
			addedCost += groupMemberCost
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

// nextApacheGroupToken extracts one ap_getword_conf token from s.
func nextApacheGroupToken(s []byte) (string, []byte) {
	s = bytes.TrimLeft(s, " \t\r\n")
	if len(s) == 0 {
		return "", nil
	}
	if s[0] != '"' {
		i := 0
		for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
			i++
		}
		return string(s[:i]), s[i:]
	}
	var out []byte
	i := 1
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			out = append(out, s[i+1])
			i += 2
			continue
		}
		if s[i] == '"' {
			i++
			break
		}
		out = append(out, s[i])
		i++
	}
	return string(out), s[i:]
}
