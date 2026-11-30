package cmd

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// maxAgeDays bounds a day count, well inside time.Duration's ~290-year range.
const maxAgeDays = 36500

// parseAge reads an --older-than age: a Go duration (90m, 24h, 168h), or a
// whole number of days with a d suffix (7d), optionally followed by a duration
// (1d12h). The commands' help advertised 7d, but time.ParseDuration has no day
// unit, so their own example was rejected (#998). Negative ages are refused.
func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	bad := fmt.Errorf("invalid age %q: want a duration like 24h or 90m, or days like 7d or 1d12h", s)
	if s == "" {
		return 0, bad
	}
	var age time.Duration
	if i := strings.IndexByte(s, 'd'); i >= 0 {
		days, err := strconv.ParseUint(s[:i], 10, 32)
		if err != nil || days > maxAgeDays {
			return 0, bad
		}
		age = time.Duration(days) * 24 * time.Hour
		s = s[i+1:]
		if s == "" {
			return age, nil
		}
	}
	rest, err := time.ParseDuration(s)
	if err != nil || rest < 0 {
		return 0, bad
	}
	return age + rest, nil
}
