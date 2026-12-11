package archive

import (
	"context"
	"errors"
	"fmt"

	"quillspan/internal/codec"
	"quillspan/internal/framing"
	"quillspan/internal/index"
	"quillspan/internal/model"
)

const maxIssues = 128

type Issue struct {
	Stage   string `json:"stage"`
	Offset  int64  `json:"offset"`
	End     int64  `json:"end,omitempty"`
	Segment uint64 `json:"segment,omitempty"`
	Lane    string `json:"lane,omitempty"`
	Row     *int   `json:"row,omitempty"`
	Detail  string `json:"detail"`
	Data    bool   `json:"data_loss_possible"`
}

func newIssue(offset int64, id uint64, stage string, err error, data bool) Issue {
	issue := Issue{Stage: stage, Offset: max(0, offset), Segment: id, Detail: err.Error(), Data: data}
	var raw *framing.ReadError
	var detail *codec.DecodeError
	switch {
	case errors.As(err, &detail):
		issue.Offset += framing.FrameBytes + int64(detail.Byte)
		issue.Lane = detail.Lane
		if detail.Row >= 0 {
			row := detail.Row
			issue.Row = &row
		}
	case errors.As(err, &raw):
		issue.Offset = raw.Offset
	}
	return issue
}

type Options struct {
	Filter       model.Filter
	Physical     bool
	ReadLimit    uint64
	ScanLimit    int64
	RequireIndex bool
	// OnLoss, when set, receives each located unreadable raw range as the
	// traversal encounters it. The callback runs before the next recovered
	// segment is emitted.
	OnLoss func(LossRange)
}

func DefaultOptions() Options {
	return Options{Filter: model.Filter{Window: model.AllTime()}, ScanLimit: framing.DefaultScanBytes}
}

type Result struct {
	Strategy         string          `json:"strategy"`
	Complete         bool            `json:"complete"`
	PublishedSamples uint64          `json:"published_samples"`
	VisitedSegments  uint64          `json:"visited_segments"`
	SelectedSegments uint64          `json:"selected_segments"`
	Issues           []Issue         `json:"issues,omitempty"`
	Losses           []LossRange     `json:"loss_ranges,omitempty"`
	SuppressedIssues uint64          `json:"suppressed_issues,omitempty"`
	IO               framing.Metrics `json:"io"`
	Directory        index.Work      `json:"directory"`
}

func (r *Result) add(issue Issue) {
	if issue.Data {
		r.Complete = false
	}
	if len(r.Issues) < maxIssues {
		r.Issues = append(r.Issues, issue)
	} else {
		r.SuppressedIssues++
	}
}

type Segment struct {
	Entry  index.Entry
	Layout codec.Layout
	Points []model.Point
}

func (a *Archive) Visit(ctx context.Context, opts Options, emit func(Segment) error) (Result, error) {
	result := Result{Complete: true, Issues: append([]Issue(nil), a.initial...)}
	if err := opts.Filter.Validate(a.catalog); err != nil {
		return result, err
	}
	if opts.ScanLimit < 0 || opts.ScanLimit > framing.MaxScanBytes {
		return result, errors.New("invalid physical scan budget")
	}
	if opts.Physical && opts.RequireIndex {
		return result, errors.New("physical and require index cannot be combined")
	}
	session := a.source.Session(ctx, opts.ReadLimit)
	var err error
	if !opts.Physical && a.directoryOK {
		result.Strategy = "indexed"
		err = a.visitIndexed(session, opts, &result, emit)
	} else if opts.RequireIndex {
		err = errors.New("usable directory required")
	} else {
		result.Strategy = "physical"
		if !opts.Physical {
			result.Strategy = "physical-fallback"
		}
		err = a.visitPhysical(session, opts, &result, emit)
	}
	result.IO = session.Metrics()
	if err != nil {
		result.Complete = false
	}
	return result, err
}

func isStop(err error) bool {
	return errors.Is(err, framing.ErrBudget) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (a *Archive) visitIndexed(session *framing.Session, opts Options, r *Result, emit func(Segment) error) error {
	entries, work, err := a.directory.Select(session, a.catalog, opts.Filter)
	r.Directory = work
	if err != nil {
		if isStop(err) || opts.RequireIndex {
			return err
		}
		offset := a.footer.Root
		var page *index.PageError
		if errors.As(err, &page) {
			offset = page.Offset
		}
		r.add(newIssue(offset, 0, "directory-page", err, false))
		r.Strategy = "physical-fallback"
		return a.visitPhysical(session, opts, r, emit)
	}
	for _, expected := range entries {
		if err := session.Check(); err != nil {
			return err
		}
		r.VisitedSegments++
		header, err := session.ReadFrameHeader(expected.Offset, expected.End())
		if err == nil && (header.Kind != framing.RoleData || header.ID != expected.ID || header.Total() != int64(expected.Bytes)) {
			err = errors.New("data envelope differs from selected directory entry")
		}
		var segment Segment
		var layout codec.Layout
		if err == nil {
			segment, layout, err = a.readSegment(session, expected.Offset, header)
		}
		if err == nil && segment.Entry != expected {
			err = errors.New("reconstructed segment differs from selected directory entry")
		}
		if err != nil {
			if isStop(err) {
				return err
			}
			issue := newIssue(expected.Offset, expected.ID, "indexed-segment", err, true)
			issue.End = expected.End()
			r.add(issue)
			clock := expected.Clock
			if clock == 0 && layout.Summary.Clock != 0 {
				clock = layout.Summary.Clock
			}
			r.recordLoss(opts, LossRange{
				Clock:     clock,
				Offset:    expected.Offset,
				End:       expected.End(),
				Segment:   expected.ID,
				Stage:     "indexed-segment",
				Detail:    err.Error(),
				LocatedBy: "directory",
			})
			continue
		}
		if err := selectPoints(segment, opts.Filter, r, emit); err != nil {
			return err
		}
	}
	return session.Check()
}

func (a *Archive) readSegment(session *framing.Session, offset int64, h framing.FrameHeader) (Segment, codec.Layout, error) {
	body, err := session.Body(offset, h, codec.MaxBytes)
	if err != nil {
		return Segment{}, codec.Layout{}, err
	}
	samples, layout, err := codec.Decode(body)
	if err != nil {
		// layout still carries the 56-byte prefix summary (clock, bounds)
		// when the failure is in a compressed lane.
		return Segment{}, layout, err
	}
	clock, ok := a.catalog.ByID(layout.Summary.Clock)
	if !ok {
		return Segment{}, layout, fmt.Errorf("segment uses missing clock %d", layout.Summary.Clock)
	}
	entry, err := index.NewEntry(offset, h, layout.Summary, clock)
	if err != nil {
		return Segment{}, layout, err
	}
	points := make([]model.Point, len(samples))
	for i, s := range samples {
		time, err := clock.Project(s.Tick)
		if err != nil {
			return Segment{}, layout, fmt.Errorf("row %d: %w", i, err)
		}
		points[i] = model.Point{
			Sample: s, Time: time, Source: model.Position{Offset: offset, Segment: h.ID, Row: uint32(i)},
		}
	}
	return Segment{Entry: entry, Layout: layout, Points: points}, layout, nil
}

func selectPoints(s Segment, filter model.Filter, r *Result, emit func(Segment) error) error {
	if !s.Entry.Matches(filter) {
		return nil
	}
	if len(s.Points) == 0 {
		return nil
	}
	if !filter.Match(s.Points[0]) || !filter.Match(s.Points[len(s.Points)-1]) {
		kept := s.Points[:0]
		for _, point := range s.Points {
			if filter.Match(point) {
				kept = append(kept, point)
			}
		}
		s.Points = kept
	}
	if len(s.Points) == 0 {
		return nil
	}
	if err := emit(s); err != nil {
		return err
	}
	r.SelectedSegments++
	r.PublishedSamples += uint64(len(s.Points))
	return nil
}
