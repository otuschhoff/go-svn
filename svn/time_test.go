package svn

import (
	"errors"
	"testing"
	"time"
)

func TestDateGoldenVectors(t *testing.T) {
	// ParseDate mirrors Apache libsvn_subr/time.c (svn_time_from_cstring):
	// canonical timestamps parse the field after '.' via svn__strtoul as an
	// integer microsecond count (0..math.MaxInt32), while OLD_TIMESTAMP_FORMAT
	// parses %06d (1..6 digits) as an integer microsecond count.
	tests := map[string]string{
		"2002-05-13T19:00:50.966679Z":                                       "2002-05-13T19:00:50.966679Z",
		"2020-01-02T00:00:00.000000Z\n":                                     "2020-01-02T00:00:00.000000Z",
		"2034-07-20T17:03:36.11379Z":                                        "2034-07-20T17:03:36.011379Z",
		"2024-06-08T13:06:14.897Z":                                          "2024-06-08T13:06:14.000897Z",
		"2020-01-05T00:00:00.0000001Z":                                      "2020-01-05T00:00:00.000001Z",
		"2020-01-05T00:00:00.1234567Z":                                      "2020-01-05T00:00:01.234567Z",
		"2024-06-08T13:06:14.Z":                                             "2024-06-08T13:06:14.000000Z",
		"2024-06-30T23:59:60.000000Z":                                       "2024-07-01T00:00:00.000000Z",
		"Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 010800)":  "2002-05-13T19:00:50.966679Z",
		"Mon 13 May 2002 22:00:50.5 (day 133, dst 1, gmt_off 010800)":       "2002-05-13T19:00:50.000005Z",
		"Sun 1 Jan 2002 00:00:00.5 (day 001, dst 0, gmt_off 0)":             "2002-01-01T00:00:00.000005Z",
		"Sat 31 Dec 2005 18:30:00.123456 (day 365, dst 0, gmt_off -018000)": "2005-12-31T23:30:00.123456Z",
		"Thu 29 Feb 2024 12:00:00.000001 (day 060, dst 0, gmt_off +003600)": "2024-02-29T11:00:00.000001Z",
	}
	for input, want := range tests {
		parsed, err := ParseDate(input)
		if err != nil {
			t.Fatalf("ParseDate(%q): %v", input, err)
		}
		if got := FormatDate(parsed); got != want {
			t.Errorf("FormatDate(ParseDate(%q)) = %q, want %q", input, got, want)
		}
	}
	for _, invalid := range []string{
		"",
		"2024-02-30T13:06:14.000000Z",
		"2024-02-30T23:59:60.000000Z",
		"2024-06-30T23:59:61.000000Z",
		"2023-02-29T13:06:14.000000Z",
		"2024-06-08T24:00:00.000000Z",
		"2024-06-08T13:06:14Z",
		"2024-06-08T13:06:14.2147483648Z",
		"Mon 13 May 2002 22:00:50.1234567 (day 133, dst 1, gmt_off 010800)",
		"Mon 13 May 2002 00:65:00.000000 (day 133, dst 1, gmt_off 000000)",
		"Mon 13 May 2002 00:00:65.000000 (day 133, dst 1, gmt_off 000000)",
		"Mon 13 May 2002 24:00:00.000000 (day 133, dst 1, gmt_off 000000)",
		"Mon 30 Feb 2002 12:00:00.000000 (day 061, dst 0, gmt_off 000000)",
		"Foo 13 May 2002 12:00:00.000000 (day 133, dst 1, gmt_off 000000)",
		"Mon 13 Foo 2002 12:00:00.000000 (day 133, dst 1, gmt_off 000000)",
		"Mon 13 May 2002 12:00:00.000000 (day 133, dst 2, gmt_off 000000)",
		"Mon 13 May 2002 12:00:00.000000 (day 13, dst 1, gmt_off 000000)",
		"Mon 13 May 2002 12:00:00.000000 (day 133, dst 1, gmt_off 1234567)",
	} {
		if _, err := ParseDate(invalid); !errors.Is(err, ErrBadDate) {
			t.Errorf("ParseDate(%q) = %v, want ErrBadDate", invalid, err)
		}
	}
}

func TestFormatDateUsesUTCAndMicroseconds(t *testing.T) {
	location := time.FixedZone("test", -7*60*60)
	value := time.Date(2024, 6, 8, 6, 6, 14, 897123999, location)
	if got, want := FormatDate(value), "2024-06-08T13:06:14.897123Z"; got != want {
		t.Fatalf("FormatDate() = %q, want %q", got, want)
	}
	// Extended years outside 1..9999 fall back cleanly to time.Time.Format.
	yearZero := time.Date(0, 1, 2, 3, 4, 5, 6000, time.UTC)
	if got, want := FormatDate(yearZero), "0000-01-02T03:04:05.000006Z"; got != want {
		t.Fatalf("FormatDate(year 0) = %q, want %q", got, want)
	}
}

func BenchmarkParseDate(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseDate("2024-06-08T13:06:14.897123Z"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseDateLegacy(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseDate("Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 010800)"); err != nil {
			b.Fatal(err)
		}
	}
}

func FuzzParseDate(f *testing.F) {
	for _, seed := range []string{"2002-05-13T19:00:50.966679Z", "", "not-a-date"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		parsed, err := ParseDate(value)
		if err == nil {
			if _, err := ParseDate(FormatDate(parsed)); err != nil {
				t.Fatalf("canonical date rejected: %v", err)
			}
		}
	})
}
