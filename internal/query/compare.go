package query

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"quillspan/internal/archive"
	"quillspan/internal/model"
)

const MaxDifferences = 4096

type CompareOptions struct {
	Left  archive.Options
	Right archive.Options
	Limit int
}

type Difference struct {
	Kind    string `json:"kind"`
	Clock   string `json:"clock"`
	Ordinal uint64 `json:"ordinal"`
	Left    *Row   `json:"left,omitempty"`
	Right   *Row   `json:"right,omitempty"`
}

type ClockDifference struct {
	Name  string       `json:"name"`
	Left  *model.Clock `json:"left,omitempty"`
	Right *model.Clock `json:"right,omitempty"`
}

type Comparison struct {
	Left             archive.Result    `json:"left"`
	Right            archive.Result    `json:"right"`
	Complete         bool              `json:"complete"`
	Equal            uint64            `json:"equal"`
	MissingLeft      uint64            `json:"missing_left"`
	MissingRight     uint64            `json:"missing_right"`
	ChangedTime      uint64            `json:"changed_time"`
	ChangedBits      uint64            `json:"changed_bits"`
	Suppressed       uint64            `json:"suppressed"`
	ClockDifferences []ClockDifference `json:"clock_differences"`
	Differences      []Difference      `json:"differences"`
}

func (c Comparison) EqualData() bool {
	return c.Complete && len(c.ClockDifferences) == 0 && c.MissingLeft == 0 && c.MissingRight == 0 &&
		c.ChangedTime == 0 && c.ChangedBits == 0
}

type namedPoint struct {
	name  string
	point model.Point
}

func named(points []model.Point, cat model.Catalog) ([]namedPoint, error) {
	result := make([]namedPoint, len(points))
	for i, p := range points {
		clock, ok := cat.ByID(p.Clock)
		if !ok {
			return nil, fmt.Errorf("decoded point references clock %d absent from catalog", p.Clock)
		}
		result[i] = namedPoint{name: clock.Name, point: p}
	}
	slices.SortFunc(result, compareNamed)
	for i := 1; i < len(result); i++ {
		if compareNamed(result[i-1], result[i]) == 0 {
			return nil, fmt.Errorf("ambiguous point %s:%d", result[i].name, result[i].point.Ordinal)
		}
	}
	return result, nil
}

func compareNamed(a, b namedPoint) int {
	switch {
	case a.name < b.name:
		return -1
	case a.name > b.name:
		return 1
	case a.point.Ordinal < b.point.Ordinal:
		return -1
	case a.point.Ordinal > b.point.Ordinal:
		return 1
	default:
		return 0
	}
}

func Compare(ctx context.Context, left, right *archive.Archive, opts CompareOptions) (Comparison, error) {
	var out Comparison
	if opts.Limit < 0 || opts.Limit > MaxDifferences {
		return out, errors.New("invalid difference display limit")
	}
	leftPoints, leftReport, err := collect(ctx, left, opts.Left)
	out.Left = leftReport
	if err != nil {
		return out, err
	}
	rightPoints, rightReport, err := collect(ctx, right, opts.Right)
	out.Right = rightReport
	if err != nil {
		return out, err
	}
	out.Complete = leftReport.Complete && rightReport.Complete
	out.ClockDifferences = compareClocks(left.Catalog(), right.Catalog(), opts)
	l, err := named(leftPoints, left.Catalog())
	if err != nil {
		return out, err
	}
	r, err := named(rightPoints, right.Catalog())
	if err != nil {
		return out, err
	}
	for i, j := 0, 0; i < len(l) || j < len(r); {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		switch {
		case i == len(l) || j < len(r) && compareNamed(l[i], r[j]) > 0:
			out.MissingLeft++
			next := NewRow(r[j].point)
			out.record(Difference{Kind: "missing-left", Clock: r[j].name, Ordinal: next.Ordinal, Right: &next}, opts.Limit)
			j++
		case j == len(r) || compareNamed(l[i], r[j]) < 0:
			out.MissingRight++
			next := NewRow(l[i].point)
			out.record(Difference{Kind: "missing-right", Clock: l[i].name, Ordinal: next.Ordinal, Left: &next}, opts.Limit)
			i++
		default:
			out.comparePair(l[i], r[j], opts.Limit)
			i++
			j++
		}
	}
	return out, nil
}

func (c *Comparison) record(item Difference, limit int) {
	if len(c.Differences) < limit {
		c.Differences = append(c.Differences, item)
	} else {
		c.Suppressed++
	}
}

func (c *Comparison) comparePair(a, b namedPoint, limit int) {
	left, right := a.point, b.point
	timeChanged := left.TimeValid != right.TimeValid ||
		(left.TimeValid && right.TimeValid && left.Time != right.Time) ||
		left.Tick != right.Tick
	bitsChanged := left.Bits != right.Bits
	if !timeChanged && !bitsChanged {
		c.Equal++
		return
	}
	if timeChanged {
		c.ChangedTime++
	}
	if bitsChanged {
		c.ChangedBits++
	}
	kind := "bits"
	if timeChanged {
		kind = "time"
		if bitsChanged {
			kind = "time-and-bits"
		}
	}
	l, r := NewRow(left), NewRow(right)
	c.record(Difference{Kind: kind, Clock: a.name, Ordinal: left.Ordinal, Left: &l, Right: &r}, limit)
}

func compareClocks(left, right model.Catalog, opts CompareOptions) []ClockDifference {
	missing := make(map[string]ClockDifference)
	for _, c := range left.Clocks() {
		if opts.Left.Filter.AcceptClock(c.ID) {
			missing[c.Name] = ClockDifference{Name: c.Name, Left: &c}
		}
	}
	for _, c := range right.Clocks() {
		if !opts.Right.Filter.AcceptClock(c.ID) {
			continue
		}
		pair := missing[c.Name]
		if pair.Left != nil && pair.Left.Origin == c.Origin && pair.Left.Step == c.Step {
			delete(missing, c.Name)
			continue
		}
		pair.Name = c.Name
		pair.Right = &c
		missing[c.Name] = pair
	}
	var result []ClockDifference
	for _, key := range slices.Sorted(maps.Keys(missing)) {
		result = append(result, missing[key])
	}
	return result
}
