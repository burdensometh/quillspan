package archive

import (
	"encoding/binary"
	"errors"
	"fmt"

	"quillspan/internal/codec"
	"quillspan/internal/framing"
	"quillspan/internal/model"
)

type walk struct {
	archive       *Archive
	session       *framing.Session
	opts          Options
	result        *Result
	extent        int64
	lastID        uint64
	clocks        map[uint32]model.Sample
	frames        uint64
	scanRemaining int64
	probeBytes    uint64
}

const maxSpeculativeBytes = 8 << 20

func (a *Archive) visitPhysical(session *framing.Session, opts Options, result *Result, emit func(Segment) error) error {
	end := a.source.Size()
	if a.footerOK {
		end = a.footer.DataEnd
	}
	w := walk{
		archive: a, session: session, opts: opts, result: result, extent: end,
		clocks: make(map[uint32]model.Sample), scanRemaining: opts.ScanLimit,
	}
	start := a.head.DataStart()
	for at := start; at < end; {
		next, done, err := w.step(at, emit)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		at = next
	}
	if a.footerOK && w.frames != uint64(a.footer.Segments) {
		result.add(newIssue(end, 0, "segment-count", fmt.Errorf("found %d frames, footer declares %d", w.frames, a.footer.Segments), true))
	}
	if !a.footerOK {
		result.add(newIssue(end, 0, "unsealed", errors.New("end of data was not independently located"), true))
	}
	return session.Check()
}

func (w *walk) step(at int64, emit func(Segment) error) (next int64, done bool, err error) {
	if err := w.session.Check(); err != nil {
		return 0, false, err
	}
	header, err := w.session.ReadFrameHeader(at, w.extent)
	if err == nil {
		switch {
		case header.Kind != framing.RoleData && !w.archive.footerOK:
			match, check := w.confirmBoundary(at, header)
			if check != nil {
				return 0, false, check
			}
			if match {
				return 0, true, nil
			}
			err = errors.New("directory boundary could not be validated")
		case header.Kind != framing.RoleData:
			err = errors.New("non-data role within sealed data extent")
		case header.ID <= w.lastID || header.ID > framing.MaxSegments:
			err = errors.New("frame id outside the ascending segment sequence")
		}
	}
	if err != nil {
		if isStop(err) {
			return 0, false, err
		}
		return w.resync(at, err)
	}
	next = at + header.Total()
	if header.ID != w.lastID+1 {
		w.result.add(newIssue(at, header.ID, "segment-sequence", fmt.Errorf("expected segment %d", w.lastID+1), true))
	}
	w.lastID = header.ID
	w.frames++
	w.result.VisitedSegments++
	segment, layout, err := w.archive.readSegment(w.session, at, header)
	if err != nil {
		if isStop(err) {
			return 0, false, err
		}
		issue := newIssue(at, header.ID, "physical-segment", err, true)
		issue.End = next
		w.result.add(issue)
		clock := layout.Summary.Clock
		if clock == 0 {
			if entry, ok := w.archive.directory.Entry(w.session, header.ID, w.archive.catalog); ok {
				clock = entry.Clock
			}
		}
		if clock == 0 {
			if recovered, _ := w.probeLostClock(at); recovered != 0 {
				clock = recovered
			}
		}
		w.result.recordLoss(w.opts, LossRange{
			Clock:     clock,
			Offset:    at,
			End:       next,
			Segment:   header.ID,
			Stage:     "physical-segment",
			Detail:    err.Error(),
			LocatedBy: "frame",
		})
		return next, false, nil
	}
	first, last := segment.Points[0].Sample, segment.Points[len(segment.Points)-1].Sample
	if previous, ok := w.clocks[first.Clock]; ok {
		if err := model.CheckNext(previous, first); err != nil {
			issue := newIssue(at, header.ID, "clock-sequence", err, true)
			issue.End = next
			w.result.add(issue)
			w.result.recordLoss(w.opts, LossRange{
				Clock:     first.Clock,
				Offset:    at,
				End:       next,
				Segment:   header.ID,
				Stage:     "clock-sequence",
				Detail:    err.Error(),
				LocatedBy: "frame",
			})
			return next, false, nil
		}
	}
	w.clocks[first.Clock] = last
	return next, false, selectPoints(segment, w.opts.Filter, w.result, emit)
}

func (w *walk) resync(at int64, cause error) (int64, bool, error) {
	issue := newIssue(at, 0, "physical-gap", cause, true)
	before := w.session.Metrics().ScanBytes
	found, _, err := w.session.FindFrame(at+1, w.extent, w.scanRemaining, func(candidate int64, h framing.FrameHeader) (bool, error) {
		if h.Kind == framing.RoleData {
			if h.ID <= w.lastID || h.ID > framing.MaxSegments {
				return false, nil
			}
			return w.confirmSample(candidate, h)
		}
		return w.confirmBoundary(candidate, h)
	})
	w.scanRemaining = max(0, w.scanRemaining-int64(w.session.Metrics().ScanBytes-before))
	if err != nil {
		issue.End = w.extent
		w.result.add(issue)
		followup := newIssue(at+1, 0, "resync", err, true)
		followup.End = w.extent
		if w.scanRemaining == 0 {
			followup.Detail += ". No scan bytes remain"
		}
		w.result.add(followup)
		w.recordResyncLoss(at, w.extent, cause)
		if isStop(err) {
			return 0, false, err
		}
		return 0, true, nil
	}
	issue.End = found
	w.result.add(issue)
	w.recordResyncLoss(at, found, cause)
	return found, false, nil
}

// recordResyncLoss attributes a lost physical span to the segment sequence
// that should have started at the damaged address when the directory is
// available, falling back to the damaged frame's own prefix.
func (w *walk) recordResyncLoss(offset, end int64, cause error) {
	loss := LossRange{
		Offset:    offset,
		End:       end,
		Stage:     "physical-gap",
		Detail:    cause.Error(),
		LocatedBy: "resync",
	}
	if id := w.lastID + 1; id >= 1 && id <= framing.MaxSegments {
		loss.Segment = id
		if entry, ok := w.archive.directory.Entry(w.session, id, w.archive.catalog); ok {
			loss.Clock = entry.Clock
		}
	}
	if loss.Clock == 0 {
		if clock, segment := w.probeLostClock(offset); clock != 0 {
			loss.Clock = clock
			if loss.Segment == 0 {
				loss.Segment = segment
			}
		}
	}
	w.result.recordLoss(w.opts, loss)
}

// probeLostClock reads a damaged frame envelope and the clock field of its
// sample prefix without decoding the lanes. It is best effort: any read or
// checksum failure yields zero values.
func (w *walk) probeLostClock(offset int64) (clock uint32, segment uint64) {
	var envelope [framing.FrameBytes]byte
	if err := w.session.ReadAt(envelope[:], offset); err != nil {
		return 0, 0
	}
	header, err := framing.DecodeFrameHeader(envelope[:])
	if err != nil || header.Kind != framing.RoleData {
		return 0, 0
	}
	segment = header.ID
	var prefix [4]byte
	if err := w.session.ReadAt(prefix[:], offset+framing.FrameBytes); err != nil {
		return 0, segment
	}
	clock = binary.LittleEndian.Uint32(prefix[:])
	if _, ok := w.archive.catalog.ByID(clock); !ok {
		return 0, segment
	}
	return clock, segment
}

func (w *walk) confirmSample(at int64, h framing.FrameHeader) (bool, error) {
	body, err := w.probe(at, h, codec.MaxBytes)
	if err != nil || body == nil {
		return false, err
	}
	layout, err := codec.Inspect(body)
	if err != nil {
		return false, nil
	}
	clock, known := w.archive.catalog.ByID(layout.Summary.Clock)
	if !known {
		return false, nil
	}
	if _, err := layout.Summary.Times(clock); err != nil {
		return false, nil
	}
	if last, ok := w.clocks[clock.ID]; ok {
		if layout.Summary.Ordinals.First <= last.Ordinal || layout.Summary.Ticks.First < last.Tick {
			return false, nil
		}
	}
	return true, nil
}

func (w *walk) confirmBoundary(at int64, h framing.FrameHeader) (bool, error) {
	if w.archive.footerOK {
		return false, nil
	}
	revision := w.archive.head.Version
	if !(revision == framing.Legacy && h.Kind == framing.RoleFlat ||
		revision == framing.Paged && (h.Kind == framing.RoleLeaf || h.Kind == framing.RoleRoot)) {
		return false, nil
	}
	body, err := w.probe(at, h, framing.MaxBody)
	return body != nil, err
}

func (w *walk) probe(at int64, h framing.FrameHeader, maxBytes uint32) ([]byte, error) {
	if h.Bytes > maxBytes {
		return nil, nil
	}
	if uint64(h.Bytes) > maxSpeculativeBytes-w.probeBytes {
		return nil, framing.ErrScanLimit
	}
	w.probeBytes += uint64(h.Bytes)
	body, err := w.session.Body(at, h, maxBytes)
	if isStop(err) {
		return nil, err
	}
	return body, nil
}
