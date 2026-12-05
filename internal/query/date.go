package query

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "sunday": time.Sunday,
	"mon": time.Monday, "monday": time.Monday,
	"tue": time.Tuesday, "tuesday": time.Tuesday,
	"wed": time.Wednesday, "wednesday": time.Wednesday,
	"thu": time.Thursday, "thursday": time.Thursday,
	"fri": time.Friday, "friday": time.Friday,
	"sat": time.Saturday, "saturday": time.Saturday,
}

// ParseDate resolves a user-supplied calendar date into canonical YYYY-MM-DD,
// or "" when input is empty or "none". Relative forms (today, tomorrow, next
// weekday, +Nd, +Nw) resolve in now's location using calendar arithmetic.
func ParseDate(input string, now time.Time) (string, error) {
	s := strings.TrimSpace(input)
	lower := strings.ToLower(s)
	if lower == "" || lower == "none" {
		return "", nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	switch lower {
	case "today":
		return today.Format(time.DateOnly), nil
	case "tomorrow":
		return today.AddDate(0, 0, 1).Format(time.DateOnly), nil
	}
	if target, ok := weekdays[lower]; ok {
		days := (int(target) - int(today.Weekday()) + 7) % 7
		if days == 0 {
			days = 7
		}
		return today.AddDate(0, 0, days).Format(time.DateOnly), nil
	}
	if strings.HasPrefix(lower, "+") && len(lower) >= 3 {
		unit := lower[len(lower)-1]
		if unit == 'd' || unit == 'w' {
			n, err := strconv.ParseUint(lower[1:len(lower)-1], 10, 64)
			if err != nil {
				return "", invalidDateError(input)
			}
			const maxDays = 365000 // ~1000 years; keeps canonical 4-digit YYYY-MM-DD
			var days uint64
			if unit == 'd' {
				if n > maxDays {
					return "", invalidDateError(input)
				}
				days = n
			} else {
				if n > maxDays/7 {
					return "", invalidDateError(input)
				}
				days = n * 7
			}
			resolved := today.AddDate(0, 0, int(days))
			if resolved.Year() < 1 || resolved.Year() > 9999 {
				return "", invalidDateError(input)
			}
			return resolved.Format(time.DateOnly), nil
		}
	}
	if len(s) == len(time.DateOnly) {
		if parsed, err := time.ParseInLocation(time.DateOnly, s, now.Location()); err == nil {
			return parsed.Format(time.DateOnly), nil
		}
	}
	return "", invalidDateError(input)
}

func invalidDateError(input string) error {
	return fmt.Errorf("invalid date %q; use YYYY-MM-DD, today, tomorrow, mon..sun, +Nd, +Nw, or none", input)
}
