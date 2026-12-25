// Package highlights holds the transcript of a video, the plan a model makes
// from it and the manifest a finished run returns.
package highlights

import (
	"fmt"
	"strings"
)

// Segment is a stretch of speech, timed in seconds.
type Segment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

// Transcript is what every later step reads.
type Transcript struct {
	Language        string    `json:"language"`
	DurationSeconds float64   `json:"duration_seconds"`
	Segments        []Segment `json:"segments"`
}

// timedText is one line per segment, prefixed with its start and end in
// seconds.
func (t Transcript) timedText() string {
	lines := make([]string, len(t.Segments))
	for i, s := range t.Segments {
		lines[i] = fmt.Sprintf("[%.1f-%.1f] %s", s.Start, s.End, s.Text)
	}
	return strings.Join(lines, "\n")
}
