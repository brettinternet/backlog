package query

import (
	"testing"
	"time"
)

// Catches calendar-arithmetic drift, weekday rollover bugs (especially when
// today is already that weekday), clear handling, and invalid inputs slipping
// into canonical YYYY-MM-DD persistence.
func TestParseDate(t *testing.T) {
	t.Parallel()
	// Wednesday 2026-12-02 14:30 UTC
	now := time.Date(2026, 12, 2, 14, 30, 0, 0, time.UTC)

	valid := []struct {
		input, want string
	}{
		{"", ""},
		{"   ", ""},
		{"none", ""},
		{"NONE", ""},
		{"2026-12-25", "2026-12-25"},
		{"  2027-01-05  ", "2027-01-05"},
		{"today", "2026-12-02"},
		{"TODAY", "2026-12-02"},
		{"tomorrow", "2026-12-03"},
		{"thu", "2026-12-03"},
		{"thursday", "2026-12-03"},
		{"fri", "2026-12-04"},
		{"sat", "2026-12-05"},
		{"sun", "2026-12-06"},
		{"mon", "2026-12-07"},
		{"tuesday", "2026-12-08"},
		{"wed", "2026-12-09"},
		{"Wednesday", "2026-12-09"},
		{"+0d", "2026-12-02"},
		{"+3d", "2026-12-05"},
		{"+1w", "2026-12-09"},
		{"+2W", "2026-12-16"},
		{"+30d", "2027-01-01"},
	}
	for _, tc := range valid {
		got, err := ParseDate(tc.input, now)
		if err != nil || got != tc.want {
			t.Errorf("ParseDate(%q) = %q, %v; want %q, nil", tc.input, got, err, tc.want)
		}
	}

	invalid := []string{
		"2026-02-30",
		"2026-13-01",
		"2026-1-5",
		"not-a-date",
		"yesterday",
		"-1d",
		"+d",
		"+w",
		"+3m",
		"+2h",
		"+9999999999d",
		"+9999999999w",
	}
	for _, input := range invalid {
		if got, err := ParseDate(input, now); err == nil {
			t.Errorf("ParseDate(%q) = %q, nil; want error", input, got)
		}
	}

	// Timezone awareness: 2026-12-02 23:30 UTC is already 2026-12-03 in UTC+2.
	plusTwo := time.FixedZone("UTC+2", 2*3600)
	localNow := time.Date(2026, 12, 2, 23, 30, 0, 0, time.UTC).In(plusTwo)
	if got, err := ParseDate("today", localNow); err != nil || got != "2026-12-03" {
		t.Errorf("ParseDate(today, UTC+2) = %q, %v; want 2026-12-03", got, err)
	}
}
