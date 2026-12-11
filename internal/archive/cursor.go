package archive

import (
	"context"
	"errors"

	"quillspan/internal/framing"
	"quillspan/internal/index"
)

// SegmentCursor is a resumable, index-backed reader over the segments a
// filter selects. It exposes directory entries without decoding their bodies
// and reads one segment on demand, enabling bounded streaming merges in the
// query layer.
type SegmentCursor struct {
	archive *Archive
	session *framing.Session
	entries []index.Entry
	work    index.Work
	pos     int
	read    uint64
	skipped uint64
}

// SelectSegments resolves the directory entries matching opts.Filter in
// physical order. It requires a usable directory and never falls back to a
// physical traversal.
func (a *Archive) SelectSegments(ctx context.Context, opts Options) (*SegmentCursor, Result, error) {
	result := Result{Complete: true, Issues: append([]Issue(nil), a.initial...)}
	if !a.directoryOK {
		return nil, result, errors.New("usable directory required")
	}
	if err := opts.Filter.Validate(a.catalog); err != nil {
		return nil, result, err
	}
	session := a.source.Session(ctx, opts.ReadLimit)
	entries, work, err := a.directory.Select(session, a.catalog, opts.Filter)
	result.Directory = work
	if err != nil {
		return nil, result, err
	}
	return &SegmentCursor{
		archive: a, session: session, entries: entries, work: work,
	}, result, nil
}

// Entries returns the selected directory entries in physical order.
func (c *SegmentCursor) Entries() []index.Entry {
	return c.entries
}

// Skip advances past count entries without reading their bodies.
func (c *SegmentCursor) Skip(count int) {
	if count > len(c.entries)-c.pos {
		count = len(c.entries) - c.pos
	}
	c.pos += count
	c.skipped += uint64(count)
}

// ReadEntry decodes a specific selected entry without moving the sequential
// position.
func (c *SegmentCursor) ReadEntry(entry index.Entry) (Segment, error) {
	segment, err := c.archive.readChecked(c.session, entry)
	if err != nil {
		return Segment{}, err
	}
	c.read++
	return segment, nil
}

// Metrics reports the I/O and directory work accumulated so far.
func (c *SegmentCursor) Metrics() Result {
	return Result{
		Strategy: "indexed", Complete: true, Directory: c.work,
		SkippedSegments: c.skipped, VisitedSegments: c.read,
		IO: c.session.Metrics(),
	}
}
