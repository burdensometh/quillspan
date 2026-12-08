package query

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"quillspan/internal/archive"
	"quillspan/internal/model"
)

const MaxPoints = 262144

type Order string

const (
	Physical      Order = "physical"
	Chronological Order = "time"
	Identity      Order = "identity"
)

type Row struct {
	Clock     uint32           `json:"clock"`
	Ordinal   uint64           `json:"ordinal"`
	Tick      int64            `json:"tick"`
	Time      *int64           `json:"time"`
	TimeValid bool             `json:"time_valid"`
	Bits      string           `json:"bits"`
	Class     model.FloatClass `json:"class"`
	Source    model.Position   `json:"source"`
}

func NewRow(p model.Point) Row {
	row := Row{
		Clock: p.Clock, Ordinal: p.Ordinal, Tick: p.Tick, TimeValid: p.TimeValid,
		Bits: model.HexBits(p.Bits), Class: model.Classify(p.Bits), Source: p.Source,
	}
	if p.TimeValid {
		time := p.Time
		row.Time = &time
	}
	return row
}

type Selection struct {
	Options archive.Options
	Order   Order
	Limit   int
}

type Report struct {
	Output    uint64         `json:"output"`
	Matched   uint64         `json:"matched"`
	Truncated bool           `json:"truncated"`
	Scan      archive.Result `json:"scan"`
}

func (s Selection) validate() error {
	switch s.Order {
	case Physical, Chronological, Identity:
	default:
		return fmt.Errorf("unknown point order %q", s.Order)
	}
	if s.Limit < 0 || s.Limit > MaxPoints {
		return fmt.Errorf("point limit must be between 0 and %d", MaxPoints)
	}
	return nil
}

func Read(ctx context.Context, a *archive.Archive, selection Selection, send func(model.Point) error) (Report, error) {
	var report Report
	if err := selection.validate(); err != nil {
		return report, err
	}
	var err error
	if selection.Order == Physical {
		report.Scan, err = a.Visit(ctx, selection.Options, func(s archive.Segment) error {
			report.Matched += uint64(len(s.Points))
			for _, p := range s.Points {
				if selection.Limit != 0 && report.Output >= uint64(selection.Limit) {
					report.Truncated = true
					break
				}
				if err := send(p); err != nil {
					return err
				}
				report.Output++
			}
			return nil
		})
		return report, err
	}
	points, scan, err := collect(ctx, a, selection.Options)
	report.Scan = scan
	report.Matched = uint64(len(points))
	if err != nil {
		return report, err
	}
	switch selection.Order {
	case Chronological:
		slices.SortFunc(points, model.ComparePoint)
	case Identity:
		slices.SortFunc(points, func(a, b model.Point) int {
			if order := model.CompareKey(a.Key(), b.Key()); order != 0 {
				return order
			}
			return model.CompareLocation(a, b)
		})
	}
	if selection.Limit != 0 && selection.Limit < len(points) {
		points = points[:selection.Limit]
		report.Truncated = true
	}
	for _, p := range points {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if err := send(p); err != nil {
			return report, err
		}
		report.Output++
	}
	return report, nil
}

func collect(ctx context.Context, a *archive.Archive, opts archive.Options) ([]model.Point, archive.Result, error) {
	points := make([]model.Point, 0, 256)
	r, err := a.Visit(ctx, opts, func(s archive.Segment) error {
		if len(s.Points) > MaxPoints-len(points) {
			return errors.New("selected points exceed materialization budget; use a smaller window or physical output order")
		}
		points = append(points, s.Points...)
		return nil
	})
	return points, r, err
}
