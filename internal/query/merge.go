package query

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"quillspan/internal/model"
)

// Coverage statuses for a merged bucket.
const (
	CoverageComplete = "complete" // every input window tile the lattice without defects
	CoverageOverlap  = "overlap"  // at least two windows cover part of the bucket
	CoverageGap      = "gap"      // a gap between windows cuts through the bucket
)

// TimeInterval is an inclusive range of shared nanosecond instants.
type TimeInterval struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// InputWindow records one envelope report participating in a merge.
type InputWindow struct {
	Index        int        `json:"index"`
	Window       WindowSpan `json:"window"`
	Origin       int64      `json:"origin"`
	Width        uint64     `json:"width"`
	ScanComplete bool       `json:"scan_complete"`
	Strategy     string     `json:"strategy,omitempty"`
	Issues       int        `json:"scan_issues"`
}

// Finding describes a coverage or scan problem that prevents the merged
// result from being treated as one complete statistics pass.
type Finding struct {
	Kind   string        `json:"kind"` // overlap, gap, scan-incomplete
	Detail string        `json:"detail"`
	Range  *TimeInterval `json:"range,omitempty"`
	Inputs []int         `json:"inputs,omitempty"`
}

// BucketCoverage explains how the supplied windows cover one merged bucket.
type BucketCoverage struct {
	Clock        uint32         `json:"clock"`
	Index        int64          `json:"index"`
	Start        int64          `json:"start"`
	End          int64          `json:"end"`
	Status       string         `json:"status"`
	Covered      *TimeInterval  `json:"covered,omitempty"`
	OverlapRange []TimeInterval `json:"overlaps,omitempty"`
	GapRange     []TimeInterval `json:"gaps,omitempty"`
}

// Coverage is the geometry audit for a merge of split window reports.
type Coverage struct {
	Complete bool             `json:"complete"`
	Inputs   []InputWindow    `json:"inputs"`
	Overlaps []TimeInterval   `json:"overlaps"`
	Gaps     []TimeInterval   `json:"gaps"`
	Buckets  []BucketCoverage `json:"buckets"`
	Findings []Finding        `json:"findings"`
}

// MergedBucket is a Bucket with its per-bucket coverage verdict.
type MergedBucket struct {
	Bucket
	Coverage BucketCoverage `json:"coverage"`
}

// MergedEnvelope is the result of combining envelope reports computed over
// adjacent (or otherwise related) windows that share one fixed Grid.
type MergedEnvelope struct {
	Origin   int64          `json:"origin"`
	Width    uint64         `json:"width"`
	Complete bool           `json:"complete"`
	Buckets  []MergedBucket `json:"buckets"`
	Coverage Coverage       `json:"coverage"`
}

// MergeEnvelopes combines separately computed envelope reports. Reports must
// share the same fixed origin and width. Buckets with the same clock and grid
// start are fused by adding their counters and re-selecting the first/last
// and exact min/max representatives with the same tie rules as a single
// Envelope pass, so representative rows keep their original source positions.
//
// Overlapping windows and gaps between windows are reported in Coverage; the
// affected buckets are marked instead of being presented as complete buckets.
func MergeEnvelopes(reports []Buckets) (MergedEnvelope, error) {
	var out MergedEnvelope
	if len(reports) == 0 {
		return out, errors.New("merge requires at least one envelope report")
	}
	grid := Grid{Origin: reports[0].Origin, Width: reports[0].Width}
	if err := grid.validate(); err != nil {
		return out, err
	}

	windows := make([]rankInterval, 0, len(reports))
	cov := Coverage{
		Inputs:   make([]InputWindow, 0, len(reports)),
		Overlaps: []TimeInterval{},
		Gaps:     []TimeInterval{},
		Buckets:  []BucketCoverage{},
		Findings: []Finding{},
	}
	for i, report := range reports {
		if report.Width != grid.Width || report.Origin != grid.Origin {
			return out, fmt.Errorf(
				"envelope report %d uses grid origin=%d width=%d; report 0 uses origin=%d width=%d: merge requires one shared fixed origin and width",
				i+1, report.Origin, report.Width, grid.Origin, grid.Width)
		}
		ri, err := windowRanks(report.Window.From, report.Window.To)
		if err != nil {
			return out, fmt.Errorf("envelope report %d: %w", i+1, err)
		}
		windows = append(windows, ri)
		cov.Inputs = append(cov.Inputs, InputWindow{
			Index:        i,
			Window:       report.Window,
			Origin:       report.Origin,
			Width:        report.Width,
			ScanComplete: report.Scan.Complete,
			Strategy:     report.Scan.Strategy,
			Issues:       len(report.Scan.Issues),
		})
		if !report.Scan.Complete {
			cov.Findings = append(cov.Findings, Finding{
				Kind:   "scan-incomplete",
				Inputs: []int{i},
				Detail: fmt.Sprintf("report %d scan is incomplete (strategy=%s, issues=%d); its bucket counts may miss damaged segments",
					i+1, report.Scan.Strategy, len(report.Scan.Issues)),
			})
		}
	}

	overlapRanks := collectOverlaps(windows, &cov)
	gapRanks := collectGaps(windows, &cov)

	cov.Overlaps = intervalsFromRanks(overlapRanks)
	cov.Gaps = intervalsFromRanks(gapRanks)
	cov.Complete = len(overlapRanks) == 0 && len(gapRanks) == 0
	for _, in := range cov.Inputs {
		if !in.ScanComplete {
			cov.Complete = false
			break
		}
	}

	states := make(map[bucketKey]*aggregate)
	for _, report := range reports {
		for _, b := range report.Buckets {
			key := bucketKey{clock: b.Clock, start: b.Start}
			state := states[key]
			if state == nil {
				merged, err := newMergedAggregate(b)
				if err != nil {
					return out, err
				}
				states[key] = &merged
				continue
			}
			if err := state.mergeSummary(b); err != nil {
				return out, err
			}
		}
	}

	keys := slices.Collect(maps.Keys(states))
	slices.SortFunc(keys, compareBucketKey)
	out.Origin = grid.Origin
	out.Width = grid.Width
	out.Complete = cov.Complete
	out.Buckets = make([]MergedBucket, 0, len(keys))
	cov.Buckets = make([]BucketCoverage, 0, len(keys))
	for _, key := range keys {
		bucket := states[key].finish()
		bc := coverageForBucket(grid, bucket, windows, overlapRanks, gapRanks)
		out.Buckets = append(out.Buckets, MergedBucket{Bucket: bucket, Coverage: bc})
		cov.Buckets = append(cov.Buckets, bc)
	}
	out.Coverage = cov
	return out, nil
}

// MergeBuckets is an explicit alias for MergeEnvelopes for callers that think
// of the operation as merging bucket summaries.
func MergeBuckets(reports []Buckets) (MergedEnvelope, error) {
	return MergeEnvelopes(reports)
}

func collectOverlaps(windows []rankInterval, cov *Coverage) []rankInterval {
	var pairwise []rankInterval
	for i := 0; i < len(windows); i++ {
		for j := i + 1; j < len(windows); j++ {
			ri, ok := intersectRanks(windows[i], windows[j])
			if !ok {
				continue
			}
			pairwise = append(pairwise, ri)
			interval := intervalFromRanks(ri)
			cov.Findings = append(cov.Findings, Finding{
				Kind:   CoverageOverlap,
				Inputs: []int{i, j},
				Range:  &interval,
				Detail: fmt.Sprintf("windows %d and %d overlap on %d..%d; points there are counted in both reports and must not be read as one complete pass",
					i+1, j+1, interval.Start, interval.End),
			})
		}
	}
	return mergeRankIntervals(pairwise)
}

func collectGaps(windows []rankInterval, cov *Coverage) []rankInterval {
	union := mergeRankIntervals(append([]rankInterval(nil), windows...))
	var gaps []rankInterval
	for i := 0; i+1 < len(union); i++ {
		left, right := union[i], union[i+1]
		if left.hi == maxRank || right.lo <= left.hi+1 {
			continue
		}
		gap := rankInterval{lo: left.hi + 1, hi: right.lo - 1}
		gaps = append(gaps, gap)
		interval := intervalFromRanks(gap)
		cov.Findings = append(cov.Findings, Finding{
			Kind:  CoverageGap,
			Range: &interval,
			Detail: fmt.Sprintf("no supplied window covers %d..%d between the adjacent window ranges; buckets touching this interval are incomplete relative to one whole-window pass",
				interval.Start, interval.End),
		})
	}
	return gaps
}

func coverageForBucket(grid Grid, b Bucket, windows, overlaps, gaps []rankInterval) BucketCoverage {
	gl, gh := grid.rangeRanks(b.Start)
	bc := BucketCoverage{Clock: b.Clock, Index: b.Index, Start: b.Start, End: b.End}

	var covered []rankInterval
	bucketRange := rankInterval{lo: gl, hi: gh}
	for _, w := range windows {
		if ri, ok := intersectRanks(w, bucketRange); ok {
			covered = append(covered, ri)
		}
	}
	covered = mergeRankIntervals(covered)
	if len(covered) == 1 {
		interval := intervalFromRanks(covered[0])
		bc.Covered = &interval
	}

	for _, o := range overlaps {
		if ri, ok := intersectRanks(o, bucketRange); ok {
			bc.OverlapRange = append(bc.OverlapRange, intervalFromRanks(ri))
		}
	}
	for _, g := range gaps {
		if ri, ok := intersectRanks(g, bucketRange); ok {
			bc.GapRange = append(bc.GapRange, intervalFromRanks(ri))
		}
	}
	switch {
	case len(bc.OverlapRange) > 0:
		bc.Status = CoverageOverlap
	case len(bc.GapRange) > 0:
		bc.Status = CoverageGap
	default:
		bc.Status = CoverageComplete
	}
	return bc
}

func pointFromRow(r Row) (model.Point, error) {
	bits, err := model.ParseBits(r.Bits)
	if err != nil {
		return model.Point{}, fmt.Errorf("representative row for clock %d ordinal %d has invalid bits %q: %w", r.Clock, r.Ordinal, r.Bits, err)
	}
	return model.Point{
		Sample: model.Sample{Clock: r.Clock, Ordinal: r.Ordinal, Tick: r.Tick, Bits: bits},
		Time:   r.Time,
		Source: r.Source,
	}, nil
}

func newMergedAggregate(b Bucket) (aggregate, error) {
	first, err := pointFromRow(b.First)
	if err != nil {
		return aggregate{}, err
	}
	last, err := pointFromRow(b.Last)
	if err != nil {
		return aggregate{}, err
	}
	a := aggregate{
		out: Bucket{
			Clock:         b.Clock,
			Index:         b.Index,
			Start:         b.Start,
			End:           b.End,
			Count:         b.Count,
			NaNs:          b.NaNs,
			PositiveZeros: b.PositiveZeros,
			NegativeZeros: b.NegativeZeros,
		},
		first: first,
		last:  last,
	}
	if b.Min != nil {
		p, err := pointFromRow(*b.Min)
		if err != nil {
			return aggregate{}, err
		}
		a.smallest = edge{point: p, order: model.OrderedValue(p.Bits)}
		a.hasNumber = true
	}
	if b.Max != nil {
		p, err := pointFromRow(*b.Max)
		if err != nil {
			return aggregate{}, err
		}
		a.largest = edge{point: p, order: model.OrderedValue(p.Bits)}
		a.hasNumber = true
	}
	return a, nil
}

// mergeSummary folds one serialized bucket summary into the aggregate. The
// counters are additive; the four representative extremes are re-selected
// with the identical comparator used while scanning points.
func (a *aggregate) mergeSummary(b Bucket) error {
	first, err := pointFromRow(b.First)
	if err != nil {
		return err
	}
	last, err := pointFromRow(b.Last)
	if err != nil {
		return err
	}
	a.out.Count += b.Count
	a.out.NaNs += b.NaNs
	a.out.PositiveZeros += b.PositiveZeros
	a.out.NegativeZeros += b.NegativeZeros
	if model.ComparePoint(first, a.first) < 0 {
		a.first = first
	}
	if model.ComparePoint(last, a.last) > 0 {
		a.last = last
	}
	if b.Min != nil {
		p, err := pointFromRow(*b.Min)
		if err != nil {
			return err
		}
		order := model.OrderedValue(p.Bits)
		if !a.hasNumber || order < a.smallest.order ||
			order == a.smallest.order && model.ComparePoint(p, a.smallest.point) < 0 {
			a.smallest = edge{point: p, order: order}
		}
		a.hasNumber = true
	}
	if b.Max != nil {
		p, err := pointFromRow(*b.Max)
		if err != nil {
			return err
		}
		order := model.OrderedValue(p.Bits)
		if !a.hasNumber || order > a.largest.order ||
			order == a.largest.order && model.ComparePoint(p, a.largest.point) < 0 {
			a.largest = edge{point: p, order: order}
		}
		a.hasNumber = true
	}
	return nil
}
