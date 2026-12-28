package svn

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	revnumBitSize     = 64
	nanosecondDigits  = 9
	secondsPerHour    = 3600
	secondsPerMinute  = 60
	isoBasicHeadBytes = 9  // "YYYYMMDDT"
	isoExtDateBytes   = 10 // "YYYY-MM-DD"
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
// HEAD. Keywords are case-insensitive. Date revisions accept Subversion's ISO-8601 extended,
// ISO-8601 basic, and space-separated date/time grammars (libsvn_subr/date.c); zoneless dates
// are interpreted in UTC for deterministic cross-environment resolution.
func ParseRevision(value string) (Revision, error) {
	value = strings.TrimSpace(value)
	if kind, ok := parseRevisionKeyword(value); ok {
		return Revision{Kind: kind}, nil
	}
	if len(value) >= 2 && value[0] == '{' && value[len(value)-1] == '}' {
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
	parsed, err := strconv.ParseInt(number, decimalBase, revnumBitSize)
	if err != nil || parsed < 0 {
		return Revision{}, fmt.Errorf("invalid revision %q", value)
	}
	return Revision{Kind: RevisionNumber, Number: Revnum(parsed)}, nil
}

func parseRevisionKeyword(value string) (RevisionKind, bool) {
	switch {
	case strings.EqualFold(value, "HEAD"):
		return RevisionHead, true
	case strings.EqualFold(value, "BASE"):
		return RevisionBase, true
	case strings.EqualFold(value, "COMMITTED"):
		return RevisionCommitted, true
	case strings.EqualFold(value, "PREV"), strings.EqualFold(value, "PREVIOUS"):
		return RevisionPrevious, true
	case strings.EqualFold(value, "WORKING"):
		return RevisionWorking, true
	default:
		return RevisionUnspecified, false
	}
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
			if braces > 0 {
				braces--
			}
		case ':':
			if braces == 0 {
				return index
			}
		}
	}
	return -1
}

type revDateHead struct {
	year, month, day             int
	rest                         string
	dateOnly, extended, spaceSep bool
}

type revClock struct {
	hour, minute, sec, nsec int
}

// parseRevisionDate implements Subversion's full-date revision grammar from
// subversion/libsvn_subr/date.c (svn_parse_date):
//   - "YYYY-MM-DD"
//   - "YYYY-MM-DDTHH:MM[:SS[(.|,)f..f]][Z|[+-]HH[:MM]]"
//   - "YYYYMMDDTHHMM[SS[(.|,)f..f]][Z|[+-]HH[MM]]"
//   - "YYYY-MM-DD HH:MM[:SS[(.|,)f..f]][ [+-]HH[MM]]"
func parseRevisionDate(value string) (time.Time, error) {
	head, ok := parseRevisionDatePrefix(value)
	if !ok {
		return time.Time{}, errUnsupportedDateFormat
	}
	if head.dateOnly {
		if parsed, valid := validCalendarTime(head.year, head.month, head.day, 0, 0, 0, 0, time.UTC); valid {
			return parsed, nil
		}
		return time.Time{}, errUnsupportedDateFormat
	}
	clock, zoneStr, ok := parseRevisionClock(head.rest, head.extended)
	if !ok {
		return time.Time{}, errUnsupportedDateFormat
	}
	loc, ok := parseRevisionZone(zoneStr, head.extended, head.spaceSep)
	if !ok {
		return time.Time{}, errUnsupportedDateFormat
	}
	parsed, valid := validCalendarTime(head.year, head.month, head.day, clock.hour, clock.minute, clock.sec, clock.nsec, loc)
	if !valid {
		return time.Time{}, errUnsupportedDateFormat
	}
	return parsed, nil
}

func parseRevisionDatePrefix(value string) (revDateHead, bool) {
	if len(value) >= isoExtDateBytes && value[4] == '-' && value[7] == '-' {
		y, okY := parseFixedDigits(value[0:4])
		m, okM := parseFixedDigits(value[5:7])
		d, okD := parseFixedDigits(value[8:10])
		if !okY || !okM || !okD {
			return revDateHead{}, false
		}
		if len(value) == isoExtDateBytes {
			return revDateHead{year: y, month: m, day: d, dateOnly: true, extended: true}, true
		}
		switch value[isoExtDateBytes] {
		case 'T':
			return revDateHead{year: y, month: m, day: d, rest: value[isoExtDateBytes+1:], extended: true}, true
		case ' ':
			return revDateHead{year: y, month: m, day: d, rest: value[isoExtDateBytes+1:], extended: true, spaceSep: true}, true
		default:
			return revDateHead{}, false
		}
	}
	if len(value) > isoBasicHeadBytes && value[8] == 'T' {
		y, okY := parseFixedDigits(value[0:4])
		m, okM := parseFixedDigits(value[4:6])
		d, okD := parseFixedDigits(value[6:8])
		if !okY || !okM || !okD {
			return revDateHead{}, false
		}
		return revDateHead{year: y, month: m, day: d, rest: value[isoBasicHeadBytes:]}, true
	}
	return revDateHead{}, false
}

func parseRevisionClock(s string, extended bool) (revClock, string, bool) {
	if len(s) < 2 {
		return revClock{}, "", false
	}
	hour, okH := parseFixedDigits(s[0:2])
	if !okH {
		return revClock{}, "", false
	}
	s = s[2:]
	if extended {
		if len(s) < 3 || s[0] != ':' {
			return revClock{}, "", false
		}
		s = s[1:]
	} else if len(s) < 2 {
		return revClock{}, "", false
	}
	minute, okM := parseFixedDigits(s[0:2])
	if !okM {
		return revClock{}, "", false
	}
	sec, nsec, rest, ok := parseOptionalSeconds(s[2:], extended)
	if !ok {
		return revClock{}, "", false
	}
	return revClock{hour: hour, minute: minute, sec: sec, nsec: nsec}, rest, true
}

func parseOptionalSeconds(s string, extended bool) (int, int, string, bool) {
	if extended {
		if len(s) < 3 || s[0] != ':' || !isDigitByte(s[1]) {
			return 0, 0, s, true
		}
		s = s[1:]
	} else if len(s) < 2 || !isDigitByte(s[0]) || !isDigitByte(s[1]) {
		return 0, 0, s, true
	}
	sec, okS := parseFixedDigits(s[0:2])
	if !okS {
		return 0, 0, "", false
	}
	nsec, rest, okF := parseOptionalFraction(s[2:])
	if !okF {
		return 0, 0, "", false
	}
	return sec, nsec, rest, true
}

func parseOptionalFraction(s string) (int, string, bool) {
	if s == "" || (s[0] != '.' && s[0] != ',') {
		return 0, s, true
	}
	s = s[1:]
	n := 0
	for n < len(s) && isDigitByte(s[n]) {
		n++
	}
	// Apache libsvn_subr/date.c templates accept 1..6 fractional digits
	// (microsecond precision); scale to nanoseconds for time.Time.
	if n == 0 || n > microsecondDigits {
		return 0, "", false
	}
	nsec := 0
	for i := range nanosecondDigits {
		nsec *= decimalBase
		if i < n {
			nsec += int(s[i] - '0')
		}
	}
	return nsec, s[n:], true
}

func parseRevisionZone(s string, extended, spaceSep bool) (*time.Location, bool) {
	if s == "" {
		return time.UTC, true
	}
	if spaceSep {
		if len(s) < 2 || s[0] != ' ' {
			return nil, false
		}
		return parseSignedZoneOffset(s[1:], false)
	}
	// Apache libsvn_subr/date.c accepts only uppercase 'Z'.
	if s == "Z" {
		return time.UTC, true
	}
	return parseSignedZoneOffset(s, extended)
}

func parseSignedZoneOffset(s string, allowColon bool) (*time.Location, bool) {
	if len(s) < 3 || (s[0] != '+' && s[0] != '-') {
		return nil, false
	}
	sign := 1
	if s[0] == '-' {
		sign = -1
	}
	s = s[1:]
	var offHour, offMin int
	var okH, okM bool
	switch len(s) {
	case 2:
		offHour, okH = parseFixedDigits(s)
		okM = true
	case 4:
		offHour, okH = parseFixedDigits(s[0:2])
		offMin, okM = parseFixedDigits(s[2:4])
	case 5:
		if !allowColon || s[2] != ':' {
			return nil, false
		}
		offHour, okH = parseFixedDigits(s[0:2])
		offMin, okM = parseFixedDigits(s[3:5])
	default:
		return nil, false
	}
	if !okH || !okM || offHour > maxHour || offMin > maxMinuteOrSecond {
		return nil, false
	}
	offsetSeconds := sign * (offHour*secondsPerHour + offMin*secondsPerMinute)
	if offsetSeconds == 0 {
		return time.UTC, true
	}
	return time.FixedZone("", offsetSeconds), true
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

func (r Revision) String() string {
	switch r.Kind {
	case RevisionNumber:
		return strconv.FormatInt(int64(r.Number), decimalBase)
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
