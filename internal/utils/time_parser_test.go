package utils

import (
	"testing"
	"time"
)

func TestParseTimeOnly(t *testing.T) {
	warsaw, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	// Reference time from the production log that exposed the ISO misparse.
	ref := time.Date(2026, 11, 18, 20, 37, 44, 0, warsaw)

	tests := []struct {
		name  string
		input string
		want  time.Time
	}{
		{"iso date and time with space", "2027-05-18 09:00", time.Date(2027, 5, 18, 9, 0, 0, 0, warsaw)},
		{"iso with T", "2027-05-18T09:00", time.Date(2027, 5, 18, 9, 0, 0, 0, warsaw)},
		{"iso with seconds", "2027-05-18T09:00:30", time.Date(2027, 5, 18, 9, 0, 30, 0, warsaw)},
		{"iso with offset keeps offset", "2027-05-18T09:00:00Z", time.Date(2027, 5, 18, 9, 0, 0, 0, time.UTC)},
		{"bare date is midnight", "2027-05-18", time.Date(2027, 5, 18, 0, 0, 0, 0, warsaw)},
		{"surrounding spaces", "  2027-05-18 09:00 ", time.Date(2027, 5, 18, 9, 0, 0, 0, warsaw)},
		{"relative still works", "in 5 minutes", ref.Add(5 * time.Minute)},
	}
	tp := NewTimeParser()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tp.ParseTimeOnly(tt.input, ref, warsaw)
			if err != nil {
				t.Fatalf("ParseTimeOnly(%q): %v", tt.input, err)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("ParseTimeOnly(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}
