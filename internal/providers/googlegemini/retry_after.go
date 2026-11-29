package googlegemini

import (
	"net/http"
	"strconv"
	"time"
)

func decimalASCII(value string) bool {
	if value == "" {
		return false
	}
	for index := range len(value) {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return true
}

// parseExecutionRetryAfter applies the execution reset horizon without changing
// the project-discovery Retry-After policy.
func parseExecutionRetryAfter(value string, now time.Time) (time.Time, bool) {
	if value == "" || now.IsZero() {
		return time.Time{}, false
	}
	now = now.Round(0).UTC()
	if decimalASCII(value) {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(maxExecutionResetHorizon/time.Second) {
			return time.Time{}, false
		}
		parsed := now.Add(time.Duration(seconds) * time.Second)
		return parsed, validExecutionReset(parsed, now)
	}
	parsed, err := time.Parse(http.TimeFormat, value)
	if err != nil {
		return time.Time{}, false
	}
	parsed = parsed.UTC()
	return parsed, validExecutionReset(parsed, now)
}
