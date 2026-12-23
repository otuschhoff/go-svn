package client

import (
	"context"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// nameHistory returns the ranges since start in which the node was called key.
func (m *mergeDriver) nameHistory(ctx context.Context, key string, start svn.Revnum) (mergeinfo.Rangelist, error) {
	var history mergeinfo.Rangelist
	err := m.base.GetLocationSegments(ctx, key, m.end, m.end, start, func(s ra.LocationSegment) error {
		if strings.TrimPrefix(s.Path, "/") == key {
			history = append(history, mergeinfo.Range{Start: s.RangeStart - 1, End: s.RangeEnd, Inheritable: true})
		}
		return nil
	})
	return history, err
}
