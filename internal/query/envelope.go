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

type BucketOptions struct {
	Selection archive.Options
	Width     uint64
}

type Bucket struct {
	Clock         uint32 `json:"clock"`
	Index         uint64 `json:"index"`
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

type Buckets struct {
	Scan    archive.Result `json:"scan"`
	Buckets []Bucket       `json:"buckets"`
}

type bucketKey struct {
	number uint64
	clock  uint32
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
	buckets := make(map[bucketKey]*aggregate)
	var err error
	output.Scan, err = a.Visit(ctx, options.Selection, func(s archive.Segment) error {
		for _, point := range s.Points {
			if !point.TimeValid {
				continue
			}
			position := model.Span(window.First, point.Time)
			key := bucketKey{number: position / options.Width, clock: point.Clock}
			entry := buckets[key]
			if entry == nil {
				if len(buckets) >= MaxBuckets {
					return fmt.Errorf("bucket count exceeds %d", MaxBuckets)
				}
				entry, err = newBucket(key, window, options.Width, point)
				if err != nil {
					return err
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
	slices.SortFunc(keys, func(a, b bucketKey) int {
		switch {
		case a.number < b.number || a.number == b.number && a.clock < b.clock:
			return -1
		case a == b:
			return 0
		default:
			return 1
		}
	})
	output.Buckets = make([]Bucket, 0, len(keys))
	for _, key := range keys {
		entry := buckets[key]
		output.Buckets = append(output.Buckets, entry.finish())
	}
	return output, nil
}

func newBucket(key bucketKey, window model.Window, width uint64, point model.Point) (*aggregate, error) {
	delta := key.number * width
	start, ok := model.AddTick(window.First, delta)
	if !ok || start > window.Last {
		return nil, errors.New("bucket start cannot be represented")
	}
	end, ok := model.AddTick(start, min(width-1, model.Span(start, window.Last)))
	if !ok {
		return nil, errors.New("bucket end cannot be represented")
	}
	return &aggregate{out: Bucket{Clock: key.clock, Index: key.number, Start: start, End: end}, first: point, last: point}, nil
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
