package query

import (
	"container/heap"
	"context"
	"errors"
	"slices"

	"quillspan/internal/archive"
	"quillspan/internal/model"
)

const MaxGapReports = 256

type CadenceOptions struct {
	Selection archive.Options
	Top       int
	Threshold uint64
}

type Gap struct {
	Clock           uint32 `json:"clock"`
	Before          Row    `json:"before"`
	After           Row    `json:"after"`
	Nanoseconds     uint64 `json:"nanoseconds"`
	Ticks           uint64 `json:"ticks"`
	SkippedOrdinals uint64 `json:"skipped_ordinals"`
}

type CadenceTrack struct {
	Clock           model.Clock `json:"clock"`
	Samples         uint64      `json:"samples"`
	Steps           uint64      `json:"steps"`
	Minimum         *uint64     `json:"minimum_ns,omitempty"`
	Maximum         uint64      `json:"maximum_ns"`
	EqualTimes      uint64      `json:"equal_times"`
	LongGaps        uint64      `json:"long_gaps"`
	SkippedOrdinals uint64      `json:"skipped_ordinals"`
	TopGaps         []Gap       `json:"top_gaps"`
}

type CadenceReport struct {
	Scan   archive.Result `json:"scan"`
	Tracks []CadenceTrack `json:"tracks"`
}

type gapPair struct {
	before   model.Point
	after    model.Point
	distance uint64
	skipped  uint64
}

func compareGap(a, b gapPair) int {
	switch {
	case a.distance < b.distance:
		return -1
	case a.distance > b.distance:
		return 1
	default:
		// An earlier interval wins the tie.
		return model.ComparePoint(b.after, a.after)
	}
}

type gapHeap []gapPair

func (g gapHeap) Len() int           { return len(g) }
func (g gapHeap) Less(i, j int) bool { return compareGap(g[i], g[j]) < 0 }
func (g gapHeap) Swap(i, j int)      { g[i], g[j] = g[j], g[i] }

func (g *gapHeap) Push(value any) {
	*g = append(*g, value.(gapPair))
}

func (g *gapHeap) Pop() any {
	list := *g
	last := list[len(list)-1]
	*g = list[:len(list)-1]
	return last
}

type cadenceState struct {
	track      CadenceTrack
	pending    model.Point
	timeAnchor *model.Point
	seen       bool
	minimum    uint64
	gaps       gapHeap
}

func Cadence(ctx context.Context, a *archive.Archive, options CadenceOptions) (CadenceReport, error) {
	var report CadenceReport
	if options.Top < 0 || options.Top > MaxGapReports {
		return report, errors.New("gap display limit is outside the supported range")
	}
	state := make(map[uint32]*cadenceState)
	for _, clock := range a.Catalog().Clocks() {
		if options.Selection.Filter.AcceptClock(clock.ID) {
			state[clock.ID] = &cadenceState{track: CadenceTrack{Clock: clock}}
		}
	}
	var err error
	report.Scan, err = a.Visit(ctx, options.Selection, func(s archive.Segment) error {
		current := state[s.Entry.Clock]
		for _, point := range s.Points {
			if err := current.observe(point, options); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return report, err
	}
	report.Tracks = make([]CadenceTrack, 0, len(state))
	for _, clock := range a.Catalog().Clocks() {
		if data := state[clock.ID]; data != nil {
			report.Tracks = append(report.Tracks, data.finish())
		}
	}
	return report, nil
}

func (c *cadenceState) observe(point model.Point, opts CadenceOptions) error {
	c.track.Samples++
	if !c.seen {
		c.pending = point
		c.seen = true
		if point.TimeValid {
			anchor := point
			c.timeAnchor = &anchor
		}
		return nil
	}
	if err := model.CheckNext(c.pending.Sample, point.Sample); err != nil {
		return err
	}
	c.pending = point
	// Intervals in common nanoseconds only span consecutive projectable
	// points; an unprojectable point breaks the time chain (its local tick
	// and ordinal remain part of the identity sequence).
	if !point.TimeValid || c.timeAnchor == nil || !c.timeAnchor.TimeValid {
		if point.TimeValid {
			anchor := point
			c.timeAnchor = &anchor
		} else {
			c.timeAnchor = nil
		}
		return nil
	}
	before := *c.timeAnchor
	if before.Time > point.Time {
		return errors.New("cadence cannot compare reversed projected times")
	}
	pair := gapPair{
		before: before, after: point,
		distance: model.Span(before.Time, point.Time),
		skipped:  point.Ordinal - before.Ordinal - 1,
	}
	anchor := point
	c.timeAnchor = &anchor
	if c.track.Steps == 0 {
		c.minimum = pair.distance
	} else {
		c.minimum = min(c.minimum, pair.distance)
	}
	c.track.Steps++
	c.track.Maximum = max(c.track.Maximum, pair.distance)
	c.track.SkippedOrdinals += pair.skipped
	if pair.distance == 0 {
		c.track.EqualTimes++
	}
	if pair.distance <= opts.Threshold {
		return nil
	}
	c.track.LongGaps++
	if len(c.gaps) < opts.Top {
		heap.Push(&c.gaps, pair)
	} else if opts.Top != 0 && compareGap(c.gaps[0], pair) < 0 {
		c.gaps[0] = pair
		heap.Fix(&c.gaps, 0)
	}
	return nil
}

func (c *cadenceState) finish() CadenceTrack {
	if c.track.Steps != 0 {
		c.track.Minimum = &c.minimum
	}
	slices.SortFunc(c.gaps, func(a, b gapPair) int {
		return compareGap(b, a)
	})
	c.track.TopGaps = make([]Gap, 0, len(c.gaps))
	for _, p := range c.gaps {
		c.track.TopGaps = append(c.track.TopGaps, Gap{
			Clock: c.track.Clock.ID, Before: NewRow(p.before), After: NewRow(p.after),
			Nanoseconds: p.distance, Ticks: model.Span(p.before.Tick, p.after.Tick), SkippedOrdinals: p.skipped,
		})
	}
	return c.track
}
