// Package report holds a week's figures and turns them into the messages. No
// number in a table comes from the model.
package report

import (
	"fmt"
	"time"
)

// Week is seven days from a Monday, in UTC. End is the next Monday, which the
// week leaves out.
type Week struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// WeekFrom is the week that starts on a Monday, given as 2026-11-23.
func WeekFrom(date string) (Week, error) {
	start, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return Week{}, fmt.Errorf("%q is not a date such as 2026-11-23", date)
	}
	if start.Weekday() != time.Monday {
		return Week{}, fmt.Errorf("%s is not a Monday", date)
	}
	return Week{Start: start, End: start.AddDate(0, 0, 7)}, nil
}

// LastFullWeek is the week that ended on or before now.
func LastFullWeek(now time.Time) Week {
	year, month, day := now.UTC().Date()
	sinceMonday := (int(now.UTC().Weekday()) + 6) % 7
	end := time.Date(year, month, day-sinceMonday, 0, 0, 0, 0, time.UTC)
	return Week{Start: end.AddDate(0, 0, -7), End: end}
}

// Previous is the week before.
func (w Week) Previous() Week {
	return Week{Start: w.Start.AddDate(0, 0, -7), End: w.Start}
}

// Label is the week as a reader sees it: Nov 23 to Nov 29, 2026.
func (w Week) Label() string {
	return w.Start.Format("Jan 2") + " to " + w.End.AddDate(0, 0, -1).Format("Jan 2, 2006")
}
