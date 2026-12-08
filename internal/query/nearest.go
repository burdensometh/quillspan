package query

import (
	"context"

	"quillspan/internal/archive"
	"quillspan/internal/model"
)

type Neighbor struct {
	Distance uint64 `json:"distance"`
	Row      Row    `json:"point"`
}

type Neighbors struct {
	Before *Neighbor      `json:"before,omitempty"`
	After  *Neighbor      `json:"after,omitempty"`
	Scan   archive.Result `json:"scan"`
}

func Nearest(ctx context.Context, a *archive.Archive, options archive.Options, at int64) (Neighbors, error) {
	var out Neighbors
	var before, after model.Point
	var foundBefore, foundAfter bool
	scan, err := a.Visit(ctx, options, func(s archive.Segment) error {
		for _, p := range s.Points {
			// Points without a usable common instant cannot be neighbors of
			// an instant and are left to identity/ordinal recovery.
			if !p.TimeValid {
				continue
			}
			if p.Time <= at && (!foundBefore || prefer(p, before, true)) {
				before = p
				foundBefore = true
			}
			if p.Time >= at && (!foundAfter || prefer(p, after, false)) {
				after = p
				foundAfter = true
			}
		}
		return nil
	})
	out.Scan = scan
	if foundBefore {
		out.Before = &Neighbor{Distance: model.Span(before.Time, at), Row: NewRow(before)}
	}
	if foundAfter {
		out.After = &Neighbor{Distance: model.Span(at, after.Time), Row: NewRow(after)}
	}
	return out, err
}

func prefer(a, b model.Point, before bool) bool {
	if a.Time != b.Time {
		if before {
			return a.Time > b.Time
		}
		return a.Time < b.Time
	}
	return model.ComparePoint(a, b) < 0
}
