package svn

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var errUnsupportedDateFormat = errors.New("unsupported date format")

// Revnum is a repository revision number.
type Revnum int64

// InvalidRevnum stands for an absent or unspecified revision number.
const InvalidRevnum Revnum = -1

// IsValid reports whether r can name a revision.
func (r Revnum) IsValid() bool { return r >= 0 }

// RevisionKind tells how a Revision is specified.
type RevisionKind uint8

// Revision kinds. RevisionNumber and RevisionDate use the matching Revision field; the others
// are keywords resolved against a repository or working copy.
const (
	RevisionUnspecified RevisionKind = iota
	RevisionNumber
	RevisionDate
	RevisionCommitted
	RevisionPrevious
	RevisionBase
	RevisionWorking
	RevisionHead
)

// Revision is a revision as given by a user: a number, a date or a keyword.
type Revision struct {
	Kind   RevisionKind
	Number Revnum
	Date   time.Time
}

// RevisionRange is a pair of revisions. Start may be younger than End.
type RevisionRange struct {
	Start Revision
	End   Revision
}

// ParseRevision parses a number with an optional "r" prefix, a "{date}" or a keyword such as
// HEAD. Keywords are case-insensitive.
func ParseRevision(value string) (Revision, error) {
	value = strings.TrimSpace(value)
	switch strings.ToUpper(value) {
	case "HEAD":
		return Revision{Kind: RevisionHead}, nil
	case "BASE":
		return Revision{Kind: RevisionBase}, nil
	case "COMMITTED":
		return Revision{Kind: RevisionCommitted}, nil
	case "PREV", "PREVIOUS":
		return Revision{Kind: RevisionPrevious}, nil
	case "WORKING":
		return Revision{Kind: RevisionWorking}, nil
	}
	if strings.HasPrefix(value, "{") && strings.HasSuffix(value, "}") {
		date, err := parseRevisionDate(value[1 : len(value)-1])
		if err != nil {
			return Revision{}, fmt.Errorf("invalid revision %q: %w", value, err)
		}
		return Revision{Kind: RevisionDate, Date: date}, nil
	}
	number := value
	if len(number) > 0 && (number[0] == 'r' || number[0] == 'R') {
		number = number[1:]
	}
	parsed, err := strconv.ParseInt(number, 10, 64)
	if err != nil || parsed < 0 {
		return Revision{}, fmt.Errorf("invalid revision %q", value)
	}
	return Revision{Kind: RevisionNumber, Number: Revnum(parsed)}, nil
}

// ParseRevisionRange parses "REV" or "REV:REV". A single revision becomes both ends.
func ParseRevisionRange(value string) (RevisionRange, error) {
	separator := revisionRangeSeparator(value)
	if separator < 0 {
		revision, err := ParseRevision(value)
		return RevisionRange{Start: revision, End: revision}, err
	}
	start, err := ParseRevision(value[:separator])
	if err != nil {
		return RevisionRange{}, err
	}
	end, err := ParseRevision(value[separator+1:])
	if err != nil {
		return RevisionRange{}, err
	}
	return RevisionRange{Start: start, End: end}, nil
}

func revisionRangeSeparator(value string) int {
	braces := 0
	for index, char := range value {
		switch char {
		case '{':
			braces++
		case '}':
			braces--
		case ':':
			if braces == 0 {
				return index
			}
		}
	}
	return -1
}

func parseRevisionDate(value string) (time.Time, error) {
	formats := []string{"2006-01-02", time.RFC3339Nano}
	for _, format := range formats {
		if parsed, err := time.Parse(format, value); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, errUnsupportedDateFormat
}

func (r Revision) String() string {
	switch r.Kind {
	case RevisionNumber:
		return strconv.FormatInt(int64(r.Number), 10)
	case RevisionDate:
		return "{" + r.Date.Format(time.RFC3339Nano) + "}"
	case RevisionCommitted:
		return "COMMITTED"
	case RevisionPrevious:
		return "PREV"
	case RevisionBase:
		return "BASE"
	case RevisionWorking:
		return "WORKING"
	case RevisionHead:
		return "HEAD"
	case RevisionUnspecified:
		return ""
	default:
		return ""
	}
}

func (r RevisionRange) String() string {
	if r.Start == r.End {
		return r.Start.String()
	}
	return r.Start.String() + ":" + r.End.String()
}
