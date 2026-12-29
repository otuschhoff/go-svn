package svn

import (
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	dateLayout            = "2006-01-02T15:04:05.000000Z"
	minCanonicalDateBytes = 21 // "YYYY-MM-DDTHH:MM:SS.Z" (svn__strtoul allows 0 digits before 'Z')
	canonicalDateLen      = 27 // "YYYY-MM-DDTHH:MM:SS.ffffffZ"
	minLegacyDateBytes    = 53
	maxLegacyDateBytes    = 68
	maxFourDigitYear      = 9999
	microsecondDigits     = 6
	nsPerMicrosecond      = 1000
	decimalBase           = 10
	maxMonth              = 12
	maxDay                = 31
	maxHour               = 23
	maxMinuteOrSecond     = 59
	maxLeapSecond         = 60 // APR apr_time_exp_t permits tm_sec == 60 for leap seconds
	legacyDayPrefix       = "(day "
	legacyDSTSep          = ", dst "
	legacyGMTOffSep       = ", gmt_off "
)

// FormatDate formats value as a canonical Subversion UTC microsecond timestamp.
func FormatDate(value time.Time) string {
	utc := value.UTC()
	year, month, day := utc.Date()
	if year < 1 || year > maxFourDigitYear {
		return utc.Truncate(time.Microsecond).Format(dateLayout)
	}
	hour, minute, sec := utc.Clock()
	usec := utc.Nanosecond() / nsPerMicrosecond
	var buf [canonicalDateLen]byte
	putDecimal(buf[0:4], year)
	buf[4] = '-'
	putDecimal(buf[5:7], int(month))
	buf[7] = '-'
	putDecimal(buf[8:10], day)
	buf[10] = 'T'
	putDecimal(buf[11:13], hour)
	buf[13] = ':'
	putDecimal(buf[14:16], minute)
	buf[16] = ':'
	putDecimal(buf[17:19], sec)
	buf[19] = '.'
	putDecimal(buf[20:26], usec)
	buf[26] = 'Z'
	return string(buf[:])
}

func putDecimal(dst []byte, v int) {
	for i := len(dst) - 1; i >= 0; i-- {
		dst[i] = byte('0' + v%decimalBase)
		v /= decimalBase
	}
}

// ParseDate parses a canonical ISO-8601 UTC timestamp or legacy Subversion date.
func ParseDate(value string) (time.Time, error) {
	if parsed, ok := parseCanonicalDate(value); ok {
		return parsed, nil
	}
	if parsed, ok, err := parseLegacyDate(value); ok {
		return parsed, err
	}
	return time.Time{}, NewError(ErrBadDate, fmt.Sprintf("%q", value))
}

func parseFixedDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := range len(s) {
		b := s[i]
		if b < '0' || b > '9' {
			return 0, false
		}
		n = n*decimalBase + int(b-'0')
	}
	return n, true
}

// parseCanonicalMicros parses the fractional field of a canonical Subversion
// timestamp as an unsigned integer microsecond count bounded to apr_int32_t
// (0..math.MaxInt32), matching libsvn_subr/time.c:155:
//
//	exploded_time.tm_usec = (apr_int32_t) svn__strtoul(c, &c);
func parseCanonicalMicros(frac string) (int64, bool) {
	var n uint64
	for i := range len(frac) {
		b := frac[i]
		if b < '0' || b > '9' {
			return 0, false
		}
		n = n*decimalBase + uint64(b-'0')
		if n > math.MaxInt32 {
			return 0, false
		}
	}
	return int64(n), true
}

// parseLegacyMicros parses the %06d microsecond field in OLD_TIMESTAMP_FORMAT
// (1..6 decimal digits interpreted as an integer microsecond count).
func parseLegacyMicros(frac string) (int, bool) {
	if len(frac) == 0 || len(frac) > microsecondDigits {
		return 0, false
	}
	return parseFixedDigits(frac)
}

// parseCanonicalDate parses "YYYY-MM-DDTHH:MM:SS.<usec>Z" with zero heap
// allocations. Matching Apache libsvn_subr/time.c:145-169
// (svn_time_from_cstring), scanning stops at the terminating 'Z' and parses
// <usec> as an integer microsecond count (0..math.MaxInt32).
func parseCanonicalDate(value string) (time.Time, bool) {
	if z := strings.IndexByte(value, 'Z'); z >= 0 {
		value = value[:z+1]
	}
	if len(value) < minCanonicalDateBytes {
		return time.Time{}, false
	}
	if value[4] != '-' || value[7] != '-' || value[10] != 'T' || value[13] != ':' || value[16] != ':' || value[19] != '.' || value[len(value)-1] != 'Z' {
		return time.Time{}, false
	}
	year, okYear := parseFixedDigits(value[0:4])
	month, okMonth := parseFixedDigits(value[5:7])
	day, okDay := parseFixedDigits(value[8:10])
	hour, okHour := parseFixedDigits(value[11:13])
	minute, okMin := parseFixedDigits(value[14:16])
	sec, okSec := parseFixedDigits(value[17:19])
	usec, okUsec := parseCanonicalMicros(value[20 : len(value)-1])
	if !okYear || !okMonth || !okDay || !okHour || !okMin || !okSec || !okUsec {
		return time.Time{}, false
	}
	return validCalendarTime(year, month, day, hour, minute, sec, time.Duration(usec)*time.Microsecond, time.UTC)
}

func validCalendarTime(year, month, day, hour, minute, sec int, subsec time.Duration, loc *time.Location) (time.Time, bool) {
	if month < 1 || month > maxMonth || day < 1 || day > maxDay || hour < 0 || hour > maxHour || minute < 0 || minute > maxMinuteOrSecond || sec < 0 || sec > maxLeapSecond {
		return time.Time{}, false
	}
	// Validate the calendar date against the non-leap, zero-subsecond base
	// before adding leap seconds and subsecond duration (matching APR
	// apr_time_exp_get: *t = days * APR_USEC_PER_SEC + xt->tm_usec) so invalid
	// dates such as 2024-02-30T23:59:60Z are still rejected.
	baseSec := min(sec, maxMinuteOrSecond)
	parsed := time.Date(year, time.Month(month), day, hour, minute, baseSec, 0, loc)
	if parsed.Year() != year || int(parsed.Month()) != month || parsed.Day() != day {
		return time.Time{}, false
	}
	if sec == maxLeapSecond {
		subsec += time.Second
	}
	if subsec != 0 {
		parsed = parsed.Add(subsec)
	}
	return parsed, true
}

// parseLegacyDate parses pre-0.14 Subversion repository dates of the form
// "Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 010800)" without
// pulling regexp into Layer 0. ok reports whether value matched the legacy
// envelope; err reports out-of-range calendar fields inside a matched envelope.
func parseLegacyDate(value string) (time.Time, bool, error) {
	if len(value) < minLegacyDateBytes || len(value) > maxLegacyDateBytes || value[3] != ' ' || !isLegacyWeekday(value[:3]) {
		return time.Time{}, false, nil
	}
	dayStr, rest, ok := strings.Cut(value[4:], " ")
	if !ok || len(dayStr) < 1 || len(dayStr) > 2 {
		return time.Time{}, false, nil
	}
	day, okDay := parseFixedDigits(dayStr)
	if !okDay || len(rest) < 18 || rest[3] != ' ' || rest[8] != ' ' {
		return time.Time{}, false, nil
	}
	month, okMonth := parseLegacyMonth(rest[:3])
	year, okYear := parseFixedDigits(rest[4:8])
	if !okMonth || !okYear {
		return time.Time{}, false, nil
	}
	clockStr, tail, ok := strings.Cut(rest[9:], " ")
	if !ok || len(clockStr) < 10 || len(clockStr) > 15 || clockStr[2] != ':' || clockStr[5] != ':' || clockStr[8] != '.' {
		return time.Time{}, false, nil
	}
	hour, okHour := parseFixedDigits(clockStr[0:2])
	minute, okMin := parseFixedDigits(clockStr[3:5])
	sec, okSec := parseFixedDigits(clockStr[6:8])
	usec, okUsec := parseLegacyMicros(clockStr[9:])
	offsetSeconds, okTail := parseLegacyTail(tail)
	if !okHour || !okMin || !okSec || !okUsec || !okTail {
		return time.Time{}, false, nil
	}
	offset := time.Duration(usec)*time.Microsecond - time.Duration(offsetSeconds)*time.Second
	parsed, valid := validCalendarTime(year, month, day, hour, minute, sec, offset, time.UTC)
	if !valid {
		return time.Time{}, true, NewError(ErrBadDate, "invalid calendar date or time")
	}
	return parsed, true, nil
}

func parseLegacyTail(tail string) (int, bool) {
	if !strings.HasPrefix(tail, legacyDayPrefix) || !strings.HasSuffix(tail, ")") {
		return 0, false
	}
	tail = tail[len(legacyDayPrefix) : len(tail)-1]
	if len(tail) < 3+len(legacyDSTSep)+1+len(legacyGMTOffSep)+1 {
		return 0, false
	}
	if _, ok := parseFixedDigits(tail[:3]); !ok || !strings.HasPrefix(tail[3:], legacyDSTSep) {
		return 0, false
	}
	tail = tail[3+len(legacyDSTSep):]
	if (tail[0] != '0' && tail[0] != '1') || !strings.HasPrefix(tail[1:], legacyGMTOffSep) {
		return 0, false
	}
	offStr := tail[1+len(legacyGMTOffSep):]
	sign := 1
	if offStr != "" && (offStr[0] == '+' || offStr[0] == '-') {
		if offStr[0] == '-' {
			sign = -1
		}
		offStr = offStr[1:]
	}
	if len(offStr) < 1 || len(offStr) > 6 {
		return 0, false
	}
	mag, ok := parseFixedDigits(offStr)
	return sign * mag, ok
}

func isLegacyWeekday(s string) bool {
	switch s {
	case "Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat":
		return true
	default:
		return false
	}
}

func parseLegacyMonth(s string) (int, bool) {
	switch s {
	case "Jan":
		return 1, true
	case "Feb":
		return 2, true
	case "Mar":
		return 3, true
	case "Apr":
		return 4, true
	case "May":
		return 5, true
	case "Jun":
		return 6, true
	case "Jul":
		return 7, true
	case "Aug":
		return 8, true
	case "Sep":
		return 9, true
	case "Oct":
		return 10, true
	case "Nov":
		return 11, true
	case "Dec":
		return 12, true
	default:
		return 0, false
	}
}
