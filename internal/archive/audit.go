package archive

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"quillspan/internal/framing"
	"quillspan/internal/index"
	"quillspan/internal/model"
)

type LaneReport struct {
	Encoding string `json:"encoding"`
	Segments uint64 `json:"segments"`
	Samples  uint64 `json:"samples"`
	Bytes    uint64 `json:"bytes"`
}

type TrackReport struct {
	Clock       model.Clock                 `json:"clock"`
	Segments    uint64                      `json:"segments"`
	Samples     uint64                      `json:"samples"`
	Untimed     uint64                      `json:"untimed_samples"`
	UntimedSegs uint64                      `json:"untimed_segments"`
	First       *model.Position             `json:"first,omitempty"`
	Last        *model.Position             `json:"last,omitempty"`
	Ticks       *model.Window               `json:"ticks,omitempty"`
	Time        *model.Window               `json:"time,omitempty"`
	Ordinals    *model.OrdinalRange         `json:"ordinals,omitempty"`
	Classes     map[model.FloatClass]uint64 `json:"classes,omitempty"`
}

type Audit struct {
	Archive         Information             `json:"archive"`
	Data            Result                  `json:"data"`
	IndexRead       framing.Metrics         `json:"index_read"`
	Directory       index.Work              `json:"directory"`
	Matches         uint64                  `json:"matching_entries"`
	DirectoryValid  bool                    `json:"directory_valid"`
	UntimedSamples  uint64                  `json:"untimed_samples"`
	UntimedSegments uint64                  `json:"untimed_segments"`
	TrackReports    []TrackReport           `json:"tracks"`
	Compression     map[string][]LaneReport `json:"compression"`
}

func (a Audit) Healthy() bool {
	return a.Data.Complete && a.DirectoryValid
}

type auditCollector struct {
	physical        map[uint64]index.Entry
	tracks          map[uint32]*TrackReport
	lanes           [3]map[string]LaneReport
	totalUntimed    uint64
	totalUntimedSeg uint64
}

func newCollector(cat model.Catalog) *auditCollector {
	c := &auditCollector{
		physical: make(map[uint64]index.Entry),
		tracks:   make(map[uint32]*TrackReport),
	}
	for _, clock := range cat.Clocks() {
		c.tracks[clock.ID] = &TrackReport{Clock: clock, Classes: make(map[model.FloatClass]uint64)}
	}
	for i := range c.lanes {
		c.lanes[i] = make(map[string]LaneReport)
	}
	return c
}

func (c *auditCollector) collect(s Segment) error {
	c.physical[s.Entry.ID] = s.Entry
	t := c.tracks[s.Entry.Clock]
	first, last := s.Points[0], s.Points[len(s.Points)-1]
	if t.First == nil {
		t.First = &first.Source
		t.Ticks = &model.Window{First: first.Tick, Last: first.Tick}
		t.Ordinals = &model.OrdinalRange{First: first.Ordinal, Last: first.Ordinal}
	}
	t.Last = &last.Source
	t.Ticks.Last = last.Tick
	t.Ordinals.Last = last.Ordinal
	t.Segments++
	t.Samples += uint64(len(s.Points))
	if s.Entry.Flags&index.EntryFlagHasUntimed != 0 {
		t.UntimedSegs++
		c.totalUntimedSeg++
	}
	for _, p := range s.Points {
		t.Classes[model.Classify(p.Bits)]++
		if p.TimeValid {
			if t.Time == nil {
				t.Time = &model.Window{First: p.Time, Last: p.Time}
			} else {
				t.Time.First = min(t.Time.First, p.Time)
				t.Time.Last = max(t.Time.Last, p.Time)
			}
		} else {
			t.Untimed++
			c.totalUntimed++
		}
	}
	for i, name := range s.Layout.Names() {
		lane := c.lanes[i][name]
		lane.Encoding = name
		lane.Segments++
		lane.Samples += uint64(len(s.Points))
		lane.Bytes += uint64(s.Layout.Widths[i])
		c.lanes[i][name] = lane
	}
	return nil
}

func (c *auditCollector) report(out *Audit) {
	out.UntimedSamples = c.totalUntimed
	out.UntimedSegments = c.totalUntimedSeg
	for _, id := range slices.Sorted(maps.Keys(c.tracks)) {
		out.TrackReports = append(out.TrackReports, *c.tracks[id])
	}
	out.Compression = make(map[string][]LaneReport, 3)
	for i, name := range []string{"time", "ordinal", "value"} {
		reports := make([]LaneReport, 0, len(c.lanes[i]))
		for _, key := range slices.Sorted(maps.Keys(c.lanes[i])) {
			reports = append(reports, c.lanes[i][key])
		}
		out.Compression[name] = reports
	}
}

func (a *Archive) Audit(ctx context.Context, readLimit uint64, scanLimit int64) (Audit, error) {
	r := Audit{Archive: a.Info()}
	c := newCollector(a.catalog)
	opts := DefaultOptions()
	opts.Physical = true
	opts.ReadLimit = readLimit
	opts.ScanLimit = scanLimit
	var err error
	r.Data, err = a.Visit(ctx, opts, c.collect)
	c.report(&r)
	if err != nil {
		return r, err
	}
	if !a.directoryOK {
		return r, nil
	}
	remainder := uint64(0)
	if readLimit != 0 {
		if r.Data.IO.ReadBytes >= readLimit {
			return r, framing.ErrBudget
		}
		remainder = readLimit - r.Data.IO.ReadBytes
	}
	session := a.source.Session(ctx, remainder)
	var entries []index.Entry
	entries, r.Directory, err = a.directory.Select(session, a.catalog, opts.Filter)
	r.IndexRead = session.Metrics()
	if err != nil {
		if isStop(err) {
			return r, err
		}
		offset := a.footer.Root
		var page *index.PageError
		if errors.As(err, &page) {
			offset = page.Offset
		}
		r.Data.add(newIssue(offset, 0, "directory-audit", err, false))
		return r, nil
	}
	for _, entry := range entries {
		physical, ok := c.physical[entry.ID]
		if ok && physical == entry {
			r.Matches++
		} else {
			issue := newIssue(entry.Offset, entry.ID, "directory-entry", errors.New("entry has no identical independently decoded segment"), false)
			issue.End = entry.End()
			r.Data.add(issue)
		}
		delete(c.physical, entry.ID)
	}
	for _, id := range slices.Sorted(maps.Keys(c.physical)) {
		e := c.physical[id]
		r.Data.add(newIssue(e.Offset, e.ID, "directory-entry", fmt.Errorf("directory omits segment %d", id), false))
	}
	r.DirectoryValid = r.Matches == uint64(len(entries)) && len(c.physical) == 0
	return r, nil
}
