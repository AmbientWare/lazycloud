package highlights

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"

	"video-highlights/internal/openai"
)

// Max is the most highlights a run cuts.
const Max = 10

const (
	minClipSeconds = 10
	maxClipSeconds = 90
	// Video sites that show chapters want the first at 0:00 and none under 10
	// seconds.
	minChapterSeconds = 10
)

const instructions = `You turn long videos into short highlight clips. The input is a transcript with
one segment per line as [start-end] text, in seconds.

Pick up to %d highlights. Each one stands on its own: a complete
point, story, answer or joke that makes sense without the rest of the video.
Each lasts %d to %d seconds, starts at a segment start and
ends at a segment end. Highlights do not overlap. List the best one first.
Give each a short, specific title and one sentence on why it works as a clip.

Split the video into chapters where the topic changes. The first chapter starts
at 0. Chapter titles are a few words each.

Summarize the video in two sentences.`

//go:embed plan.schema.json
var planSchema jsontext.Value

// Chapter is where a topic starts.
type Chapter struct {
	StartSeconds float64 `json:"start_seconds"`
	Title        string  `json:"title"`
}

// Highlight is a stretch of the video worth a clip.
type Highlight struct {
	StartSeconds float64 `json:"start_seconds"`
	EndSeconds   float64 `json:"end_seconds"`
	Title        string  `json:"title"`
	Reason       string  `json:"reason"`
}

func (h Highlight) overlaps(other Highlight) bool {
	return h.StartSeconds < other.EndSeconds && other.StartSeconds < h.EndSeconds
}

// Plan is what a model proposes for a video.
type Plan struct {
	Summary    string      `json:"summary"`
	Chapters   []Chapter   `json:"chapters"`
	Highlights []Highlight `json:"highlights"`
}

// Pick has a model plan the video, and keeps the part of its plan that fits.
func Pick(ctx context.Context, apiKey, model string, transcript Transcript, limit int) (Plan, error) {
	var draft Plan
	prompt := fmt.Sprintf(instructions, limit, minClipSeconds, maxClipSeconds)
	if err := openai.Ask(ctx, apiKey, model, prompt, transcript.timedText(), planSchema, &draft); err != nil {
		return Plan{}, err
	}
	return draft.fitted(transcript, limit), nil
}

// fitted keeps the picks that fit the video, cut on whole segments, best first.
func (p Plan) fitted(transcript Transcript, limit int) Plan {
	fitted := Plan{
		Summary:  strings.TrimSpace(p.Summary),
		Chapters: cleanChapters(p.Chapters, transcript.DurationSeconds),
	}
	for _, pick := range p.Highlights {
		if len(fitted.Highlights) == limit {
			break
		}
		snapped, ok := snapToSegments(pick, transcript.Segments)
		if ok && !slices.ContainsFunc(fitted.Highlights, snapped.overlaps) {
			fitted.Highlights = append(fitted.Highlights, snapped)
		}
	}
	return fitted
}

// snapToSegments widens a pick to the segments it touches, so no clip starts or
// ends mid-sentence.
//
// A pick longer than maxClipSeconds ends at the last segment that fits; one
// shorter than minClipSeconds, or touching no speech, is dropped.
func snapToSegments(pick Highlight, segments []Segment) (Highlight, bool) {
	var touched []Segment
	for _, s := range segments {
		if s.End > pick.StartSeconds && s.Start < pick.EndSeconds {
			touched = append(touched, s)
		}
	}
	if len(touched) == 0 {
		return pick, false
	}
	start := touched[0].Start
	end := touched[len(touched)-1].End
	if end-start > maxClipSeconds {
		end = start + maxClipSeconds
		for _, s := range slices.Backward(touched) {
			if s.End <= start+maxClipSeconds {
				end = s.End
				break
			}
		}
	}
	pick.StartSeconds, pick.EndSeconds = start, end
	return pick, end-start >= minClipSeconds
}

func cleanChapters(chapters []Chapter, duration float64) []Chapter {
	var kept []Chapter
	sorted := slices.SortedStableFunc(slices.Values(chapters), func(a, b Chapter) int {
		return cmp.Compare(a.StartSeconds, b.StartSeconds)
	})
	for _, chapter := range sorted {
		chapter.Title = strings.TrimSpace(chapter.Title)
		if chapter.Title == "" || chapter.StartSeconds < 0 || chapter.StartSeconds > duration-minChapterSeconds {
			continue
		}
		if len(kept) > 0 && chapter.StartSeconds-kept[len(kept)-1].StartSeconds < minChapterSeconds {
			continue
		}
		kept = append(kept, chapter)
	}
	if len(kept) > 0 {
		kept[0].StartSeconds = 0
	}
	return kept
}
