package utils

import (
	"fmt"
	"strings"
	"time"

	"github.com/olebedev/when"
	"github.com/olebedev/when/rules/common"
	"github.com/olebedev/when/rules/en"
)

type TimeParser struct {
	parser *when.Parser
}

func NewTimeParser() *TimeParser {
	w := when.New(nil)
	w.Add(en.All...)
	w.Add(common.All...)

	return &TimeParser{
		parser: w,
	}
}

// ParseTime extracts time from a natural-language reminder string and returns the
// time plus the remaining message text (after the time expression is removed).
// Used by the one-shot reminder path where the LLM packs both into one string.
func (tp *TimeParser) ParseTime(input string, referenceTime time.Time, timezone *time.Location) (*time.Time, string, error) {
	if timezone == nil {
		timezone = time.UTC
	}
	localRef := referenceTime.In(timezone)

	result, err := tp.parser.Parse(input, localRef)
	if err != nil || result == nil {
		return nil, "", fmt.Errorf("could not parse time from input")
	}

	parsedTime := result.Time
	message := strings.TrimSpace(strings.Replace(input, result.Text, "", 1))
	if message == "" {
		return nil, "", fmt.Errorf("no reminder message provided")
	}
	return &parsedTime, message, nil
}

// absoluteLayouts are tried, in timezone, before natural-language parsing. The `when`
// parser has no rule for ISO dates: given "2027-05-18 09:00" it matches the fragment
// "05-18" as 05:18 today and silently drops the year, the date and the real time.
var absoluteLayouts = []string{
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
	"2006-01-02",
}

// ParseTimeOnly parses an absolute ISO-style timestamp or a natural-language time
// expression, without requiring a residual message. Absolute timestamps without an
// offset are interpreted in timezone; a bare date means midnight.
func (tp *TimeParser) ParseTimeOnly(input string, referenceTime time.Time, timezone *time.Location) (*time.Time, error) {
	if timezone == nil {
		timezone = time.UTC
	}
	trimmed := strings.TrimSpace(input)
	for _, layout := range absoluteLayouts {
		if t, err := time.ParseInLocation(layout, trimmed, timezone); err == nil {
			return &t, nil
		}
	}

	localRef := referenceTime.In(timezone)
	result, err := tp.parser.Parse(input, localRef)
	if err != nil || result == nil {
		return nil, fmt.Errorf("could not parse time from %q", input)
	}
	return &result.Time, nil
}

// GetUserTimezone attempts to load timezone; returns an error if the name is invalid.
func GetUserTimezone(timezoneStr string) (*time.Location, error) {
	if timezoneStr == "" {
		return nil, fmt.Errorf("timezone is required")
	}
	loc, err := time.LoadLocation(timezoneStr)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", timezoneStr, err)
	}
	return loc, nil
}
