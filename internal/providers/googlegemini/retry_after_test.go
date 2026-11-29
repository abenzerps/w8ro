package googlegemini

import (
	"net/http"
	"testing"
	"time"
)

func TestParseRetryAfterStrictBounds(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.FixedZone("UTC+03", 3*60*60))
	utcNow := now.UTC()
	horizon := utcNow.Add(32 * 24 * time.Hour)
	legacyDate := utcNow.Add(time.Hour).In(time.FixedZone("GMT", 0)).Format(time.RFC850)
	tests := []struct {
		name  string
		value string
		want  time.Time
	}{
		{name: "empty value"},
		{name: "zero delay", value: "0"},
		{name: "one second", value: "1", want: utcNow.Add(time.Second)},
		{name: "one day", value: "86400", want: utcNow.Add(24 * time.Hour)},
		{name: "exact delay horizon", value: "2764800", want: horizon},
		{name: "delay beyond horizon", value: "2764801"},
		{name: "delay overflows uint64", value: "18446744073709551616"},
		{name: "signed delay", value: "+1"},
		{name: "leading space", value: " 1"},
		{name: "trailing space", value: "1 "},
		{name: "fractional delay", value: "1.0"},
		{name: "exact date horizon", value: horizon.Format(http.TimeFormat), want: horizon},
		{name: "date beyond horizon", value: horizon.Add(time.Second).Format(http.TimeFormat)},
		{name: "past date", value: utcNow.Add(-time.Second).Format(http.TimeFormat)},
		{name: "date at now", value: utcNow.Format(http.TimeFormat)},
		{name: "obsolete date format", value: legacyDate},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := parseExecutionRetryAfter(test.value, now)
			wantOK := !test.want.IsZero()
			if ok != wantOK || ok && (!got.Equal(test.want) || got.Location() != time.UTC) {
				t.Fatalf("parseExecutionRetryAfter(%q) = (%v, %t), want (%v, %t)", test.value, got, ok, test.want, wantOK)
			}
		})
	}
	t.Run("zero clock", func(t *testing.T) {
		if _, ok := parseExecutionRetryAfter("1", time.Time{}); ok {
			t.Fatal("retry delay accepted with a zero clock")
		}
	})
}

func TestExactRetryAfterRejectsMultipleValues(t *testing.T) {
	header := make(http.Header)
	header.Add("Retry-After", "60")
	if got := exactRetryAfter(header); got != "60" {
		t.Fatalf("single Retry-After = %q", got)
	}
	header.Add("Retry-After", "120")
	if got := exactRetryAfter(header); got != "" {
		t.Fatalf("multiple Retry-After values accepted: %q", got)
	}
}
