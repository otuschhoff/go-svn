package ra

import (
	"github.com/otuschhoff/go-svn/svn"
)

// LogOptions selects the paths, inclusive revision range, and details for Session.Log.
type LogOptions struct {
	Paths                []string
	Start                svn.Revnum
	End                  svn.Revnum
	Limit                int
	DiscoverChangedPaths bool
	StrictNodeHistory    bool
	IncludeMerged        bool
	RevProps             []string
}
