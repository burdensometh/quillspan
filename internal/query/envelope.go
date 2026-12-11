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

const MaxBuckets = 65536

// BucketOptions selects the points and the fixed bucket lattice.
//
// When OriginSet is false the lattice is anchored at the selection window's
// First instant, preserving the historical per-window behaviour. Callers that
// split one span into adjacent windows must set the same explicit Origin on
// every run so the seam buckets share an identity and can be merged.
type BucketOptions struct {
	Selection archive.Options
	Width     uint64
	Origin    int64
	OriginSet bool
}

type Bucket struct {
	Clock         uint32 `json:"clock"`
	Index         int64  `json:"index"`
	Start         int64  `json:"start"`
	End           int64  `json:"end"`
	Count         uint64 `json:"count"`
	NaNs          uint64 `json:"nans"`
	PositiveZeros uint64 `json:"positive_zeros"`
	NegativeZeros uint64 `json:"negative_zeros"`
	First         Row    `json:"first"`
	Last          Row    `json:"last"`
	Min           *Row   `json:"min,omitempty"`
	Max           *Row   `json:"max,omitempty"`
}

// WindowSpan is the inclusive shared-time window a report was computed for.
type WindowSpan struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

type Buckets struct {
	Origin  int64          `json:"origin"`
	Width   uint64         `json:"width"`
	Window  WindowSpan     `json:"window"`
	Scan    archive.Result `json:"scan"`
	Buckets []Bucket       `json:"buckets"`
}

type bucketKey struct {
	clock uint32
	start int64
}

type edge struct {
	point model.Point
	order uint64
}

type aggregate struct {
	out       Bucket
	first     model.Point
	last      model.Point
	smallest  edge
	largest   edge
	hasNumber bool
}

func Envelope(ctx context.Context, a *archive.Archive, options BucketOptions) (Buckets, error) {
	var output Buckets
	window := options.Selection.Filter.Window
	if options.Width == 0 {
		return output, errors.New("bucket width must be positive")
	}
	if err := window.Validate(); err != nil {
		return output, err
	}
	origin := window.First
	if options.OriginSet {
		origin = options.Origin
	}
	grid := Grid{Origin: origin, Width: options.Width}
	output.Origin = origin
	output.Width = options.Width
	output.Window = WindowSpan{From: window.First, To: window.Last}

	buckets := make(map[bucketKey]*aggregate)
	var err error
	output.Scan, err = a.Visit(ctx, options.Selection, func(s archive.Segment) error {
		for _, point := range s.Points {
			index, start, coordErr := grid.coordinate(point.Time)
			if coordErr != nil {
				return coordErr
			}
			key := bucketKey{clock: point.Clock, start: start}
			entry := buckets[key]
			if entry == nil {
				if len(buckets) >= MaxBuckets {
					return fmt.Errorf("bucket count exceeds %d", MaxBuckets)
				}
				entry = &aggregate{
					out: Bucket{
						Clock: key.clock, Index: index,
						Start: start, End: grid.endTime(start),
					},
					first: point,
					last:  point,
				}
				buckets[key] = entry
			}
			entry.add(point)
		}
		return nil
	})
	if err != nil {
		return output, err
	}
	keys := slices.Collect(maps.Keys(buckets))
	slices.SortFunc(keys, compareBucketKey)
	output.Buckets = make([]Bucket, 0, len(keys))
	for _, key := range keys {
		output.Buckets = append(output.Buckets, buckets[key].finish())
	}
	return output, nil
}

func compareBucketKey(a, b bucketKey) int {
	if a.start != b.start {
		if a.start < b.start {
			return -1
		}
		return 1
	}
	if a.clock != b.clock {
		if a.clock < b.clock {
			return -1
		}
		return 1
	}
	return 0
}

func (a *aggregate) add(p model.Point) {
	a.out.Count++
	if model.ComparePoint(p, a.first) < 0 {
		a.first = p
	}
	if model.ComparePoint(p, a.last) > 0 {
		a.last = p
	}
	switch model.Classify(p.Bits) {
	case model.QuietNaN, model.SignalingNaN:
		a.out.NaNs++
		return
	case model.PositiveZero:
		a.out.PositiveZeros++
	case model.NegativeZero:
		a.out.NegativeZeros++
	}
	order := model.OrderedValue(p.Bits)
	if !a.hasNumber || order < a.smallest.order ||
		order == a.smallest.order && model.ComparePoint(p, a.smallest.point) < 0 {
		a.smallest = edge{point: p, order: order}
	}
	if !a.hasNumber || order > a.largest.order ||
		order == a.largest.order && model.ComparePoint(p, a.largest.point) < 0 {
		a.largest = edge{point: p, order: order}
	}
	a.hasNumber = true
}

func (a *aggregate) finish() Bucket {
	a.out.First = NewRow(a.first)
	a.out.Last = NewRow(a.last)
	if a.hasNumber {
		lo, hi := NewRow(a.smallest.point), NewRow(a.largest.point)
		a.out.Min = &lo
		a.out.Max = &hi
	}
	return a.out
}
