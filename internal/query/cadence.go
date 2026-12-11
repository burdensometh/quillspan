package query

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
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
	// Uncertain marks an interval whose two recovered endpoints are not
	// consecutive samples of a fully readable stream: a located raw range
	// between the endpoint frames was damaged or lost, so the interval
	// length cannot be confirmed from the archive.
	Uncertain bool `json:"uncertain,omitempty"`
	// Ranges are the located archive byte ranges that make this interval
	// unconfirmable.
	Ranges []archive.LossRange `json:"ranges,omitempty"`
}

// AffectedClock names a clock whose cadence stream crosses one or more
// located unreadable ranges, together with those raw ranges.
type AffectedClock struct {
	Clock         model.Clock         `json:"clock"`
	UncertainGaps uint64              `json:"uncertain_gaps"`
	Ranges        []archive.LossRange `json:"ranges"`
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
	// UncertainGaps lists every interval spanning a located damage range,
	// independent of the -top and -threshold limits.
	UncertainGaps []Gap `json:"uncertain_gaps,omitempty"`
	// DamageRanges lists the located raw ranges attributed to this clock.
	DamageRanges []archive.LossRange `json:"damage_ranges,omitempty"`
}

type CadenceReport struct {
	Scan     archive.Result  `json:"scan"`
	Tracks   []CadenceTrack  `json:"tracks"`
	Affected []AffectedClock `json:"affected_clocks,omitempty"`
}

type gapPair struct {
	before    model.Point
	after     model.Point
	distance  uint64
	skipped   uint64
	uncertain bool
	ranges    []archive.LossRange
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
	clockID    uint32
	pending    model.Point
	seen       bool
	minimum    uint64
	gaps       gapHeap
	uncertain  []gapPair
	pendingEnd int64 // exclusive end of the frame holding pending
	frameEnd   int64 // exclusive end of the segment currently observed
}

func Cadence(ctx context.Context, a *archive.Archive, options CadenceOptions) (CadenceReport, error) {
	var report CadenceReport
	if options.Top < 0 || options.Top > MaxGapReports {
		return report, errors.New("gap display limit is outside the supported range")
	}
	state := make(map[uint32]*cadenceState)
	for _, clock := range a.Catalog().Clocks() {
		if options.Selection.Filter.AcceptClock(clock.ID) {
			state[clock.ID] = &cadenceState{track: CadenceTrack{Clock: clock}, clockID: clock.ID}
		}
	}
	// Loss ranges are streamed by the archive traversal at each damage site,
	// before the segment following the gap is emitted.
	var losses []archive.LossRange
	options.Selection.OnLoss = func(loss archive.LossRange) {
		losses = append(losses, loss)
	}
	var err error
	report.Scan, err = a.Visit(ctx, options.Selection, func(s archive.Segment) error {
		current := state[s.Entry.Clock]
		if current == nil {
			return nil
		}
		current.beginSegment(s)
		for _, point := range s.Points {
			if err := current.observe(point, options, losses); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return report, err
	}
	report.Tracks = make([]CadenceTrack, 0, len(state))
	report.Affected = make([]AffectedClock, 0)
	for _, clock := range a.Catalog().Clocks() {
		data := state[clock.ID]
		if data == nil {
			continue
		}
		track := data.finish(losses)
		report.Tracks = append(report.Tracks, track)
		if len(track.UncertainGaps) > 0 || len(track.DamageRanges) > 0 {
			report.Affected = append(report.Affected, AffectedClock{
				Clock:         clock,
				UncertainGaps: uint64(len(track.UncertainGaps)),
				Ranges:        track.DamageRanges,
			})
		}
	}
	return report, nil
}

func (c *cadenceState) beginSegment(s archive.Segment) {
	c.frameEnd = s.Entry.End()
}

// matchLosses returns the located raw ranges lying between the frame that
// holds the pending point and the frame that holds the new point. Ranges
// attributed to another clock never mark this clock's interval; unattributed
// ranges are matched by their physical position.
func (c *cadenceState) matchLosses(after model.Point, losses []archive.LossRange) []archive.LossRange {
	var matched []archive.LossRange
	for i := range losses {
		loss := losses[i]
		if loss.Clock != 0 && loss.Clock != c.clockID {
			continue
		}
		if loss.Offset < c.pendingEnd || loss.End > after.Source.Offset {
			continue
		}
		matched = append(matched, loss)
	}
	return matched
}

func (c *cadenceState) observe(point model.Point, opts CadenceOptions, losses []archive.LossRange) error {
	c.track.Samples++
	if !c.seen {
		c.pending = point
		c.pendingEnd = c.frameEnd
		c.seen = true
		return nil
	}
	if err := model.CheckNext(c.pending.Sample, point.Sample); err != nil {
		return err
	}
	if c.pending.Time > point.Time {
		return errors.New("cadence cannot compare reversed projected times")
	}
	matched := c.matchLosses(point, losses)
	pair := gapPair{
		before: c.pending, after: point,
		distance:  model.Span(c.pending.Time, point.Time),
		skipped:   point.Ordinal - c.pending.Ordinal - 1,
		uncertain: len(matched) > 0,
		ranges:    matched,
	}
	c.pending = point
	c.pendingEnd = c.frameEnd
	if pair.uncertain {
		c.uncertain = append(c.uncertain, pair)
	}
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

func (c *cadenceState) toGap(p gapPair) Gap {
	return Gap{
		Clock:           c.track.Clock.ID,
		Before:          NewRow(p.before),
		After:           NewRow(p.after),
		Nanoseconds:     p.distance,
		Ticks:           model.Span(p.before.Tick, p.after.Tick),
		SkippedOrdinals: p.skipped,
		Uncertain:       p.uncertain,
		Ranges:          p.ranges,
	}
}

func (c *cadenceState) finish(losses []archive.LossRange) CadenceTrack {
	if c.track.Steps != 0 {
		c.track.Minimum = &c.minimum
	}
	slices.SortFunc(c.gaps, func(a, b gapPair) int {
		return compareGap(b, a)
	})
	c.track.TopGaps = make([]Gap, 0, len(c.gaps))
	for _, p := range c.gaps {
		c.track.TopGaps = append(c.track.TopGaps, c.toGap(p))
	}
	slices.SortFunc(c.uncertain, func(a, b gapPair) int {
		return compareGap(b, a)
	})
	c.track.UncertainGaps = make([]Gap, 0, len(c.uncertain))
	rangeSet := make(map[string]struct{})
	addRange := func(loss archive.LossRange) {
		key := fmtRangeKey(loss)
		if _, ok := rangeSet[key]; ok {
			return
		}
		rangeSet[key] = struct{}{}
		c.track.DamageRanges = append(c.track.DamageRanges, loss)
	}
	for _, loss := range losses {
		if loss.Clock == c.clockID {
			addRange(loss)
		}
	}
	for _, p := range c.uncertain {
		c.track.UncertainGaps = append(c.track.UncertainGaps, c.toGap(p))
		for _, loss := range p.ranges {
			addRange(loss)
		}
	}
	slices.SortFunc(c.track.DamageRanges, func(a, b archive.LossRange) int {
		if a.Offset != b.Offset {
			return cmp.Compare(a.Offset, b.Offset)
		}
		return cmp.Compare(a.End, b.End)
	})
	return c.track
}

func fmtRangeKey(loss archive.LossRange) string {
	return fmt.Sprintf("%d:%d:%d:%s", loss.Offset, loss.End, loss.Segment, loss.Stage)
}
