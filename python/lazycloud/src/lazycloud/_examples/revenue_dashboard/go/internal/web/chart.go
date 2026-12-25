package web

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"revenue-dashboard/internal/revenue"
)

const (
	chartHeight   = 244
	plotTop       = 44
	plotBottom    = 196
	slot          = 100
	tickCharWidth = 7
)

// chart is net revenue per day as a line over a zero baseline, so a day of net
// refunds dips below it.
type chart struct {
	Width, Height, Bottom, Gutter int

	Ticks []tick
	Weeks []series
	Days  []dayMark
	Peak  *peak
}

type tick struct {
	Class, Y, Label string
}

// series is one week's line, the area under it and a dot per day.
type series struct {
	Class            string
	Line, Area, Dots string
}

type dayMark struct {
	Day         revenue.Day
	Number      int
	Net         string
	Left, Width int
	Percent     string
}

type peak struct{ Percent, Y, Anchor, Label string }

type point struct{ x, y float64 }

func newChart(summary revenue.CurrencySummary) chart {
	var lowest, highest int64
	best := 0
	for i, day := range summary.Days {
		net := day.Totals.NetCents
		lowest, highest = min(lowest, net), max(highest, net)
		if net > summary.Days[best].Totals.NetCents {
			best = i
		}
	}
	step := tickStep(max(1, highest-lowest))
	low, high := -roundUp(-lowest, step), max(step, roundUp(highest, step))
	y := func(cents int64) float64 {
		return plotBottom - float64(cents-low)*(plotBottom-plotTop)/float64(high-low)
	}

	c := chart{Width: slot * len(summary.Days), Height: chartHeight, Bottom: plotBottom}
	whole := step%unitCents(summary.Currency) == 0
	longest := 0
	for cents := low; cents <= high; cents += step {
		t := tick{Class: "grid", Y: pixels(y(cents)), Label: formatMoney(cents, summary.Currency, !whole)}
		if cents == 0 {
			t.Class = "zero"
		}
		longest = max(longest, utf8.RuneCountInString(t.Label))
		c.Ticks = append(c.Ticks, t)
	}
	c.Gutter = 20 + tickCharWidth*longest

	points := make([]point, len(summary.Days))
	for i, day := range summary.Days {
		points[i] = point{x: slot*float64(i) + slot/2, y: y(day.Totals.NetCents)}
		c.Days = append(c.Days, dayMark{
			Day:     day.Day,
			Number:  day.Day.Start().Day(),
			Net:     money(day.Totals.NetCents, summary.Currency),
			Left:    slot * i,
			Width:   slot,
			Percent: percent(i, len(points)),
		})
	}
	before, _ := summary.Weeks()
	split := len(before)
	join := point{x: slot * float64(split), y: (points[split-1].y + points[split].y) / 2}
	c.Weeks = []series{
		newSeries("before", points[:split], append(points[:split:split], join), y(0)),
		newSeries("after", points[split:], append([]point{join}, points[split:]...), y(0)),
	}

	if net := summary.Days[best].Totals.NetCents; net > 0 {
		c.Peak = &peak{
			Percent: percent(best, len(points)),
			Y:       pixels(points[best].y),
			Anchor:  "middle",
			Label:   money(net, summary.Currency),
		}
		if best < 2 {
			c.Peak.Anchor = "start"
		} else if best > len(points)-3 {
			c.Peak.Anchor = "end"
		}
	}
	return c
}

// tickStep is the smallest of 1, 2 or 5 times a power of ten that covers span
// in five steps.
func tickStep(span int64) int64 {
	for magnitude := int64(1); ; magnitude *= 10 {
		for _, factor := range []int64{1, 2, 5} {
			if factor*magnitude*5 >= span {
				return factor * magnitude
			}
		}
	}
}

func roundUp(cents, step int64) int64 { return (cents + step - 1) / step * step }

func pixels(y float64) string { return strconv.FormatFloat(y, 'f', 1, 64) }

func percent(index, count int) string {
	return fmt.Sprintf("%.2f%%", (float64(index)+0.5)*100/float64(count))
}

func newSeries(class string, days, line []point, zero float64) series {
	var dots strings.Builder
	for _, p := range days {
		fmt.Fprintf(&dots, "M%.0f,%.1fh0", p.x, p.y)
	}
	corners := make([]string, len(line))
	for i, p := range line {
		corners[i] = fmt.Sprintf("%.0f,%.1f", p.x, p.y)
	}
	path := "M" + strings.Join(corners, "L")
	return series{
		Class: class,
		Line:  path,
		Area:  fmt.Sprintf("%sV%.1fH%.0fZ", path, zero, line[0].x),
		Dots:  dots.String(),
	}
}
