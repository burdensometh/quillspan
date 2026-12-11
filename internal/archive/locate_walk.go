package archive

import (
	"errors"
	"fmt"

	"quillspan/internal/codec"
	"quillspan/internal/framing"
	"quillspan/internal/model"
)

// locateWalk is a physical traversal for bit-pattern lookup. Without an index
// every data segment is a candidate, so any frame that cannot be decoded is
// both an issue and an unreadable candidate whose matches may be missing.
type locateWalk struct {
	archive       *Archive
	session       *framing.Session
	opts          Options
	report        *LocateReport
	want          map[uint64]struct{}
	extent        int64
	lastID        uint64
	clocks        map[uint32]model.Sample
	frames        uint64
	scanRemaining int64
}

func (w *locateWalk) step(at int64, emit func(model.Point) error) (next int64, done bool, err error) {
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
		w.report.add(newIssue(at, header.ID, "segment-sequence",
			fmt.Errorf("expected segment %d", w.lastID+1), true))
	}
	w.lastID = header.ID
	w.frames++
	w.report.VisitedSegments++

	segment, decodeErr := w.archive.readSegment(w.session, at, header)
	if decodeErr != nil {
		if isStop(decodeErr) {
			return 0, false, decodeErr
		}
		issue := newIssue(at, header.ID, "physical-segment", decodeErr, true)
		issue.End = next
		w.report.add(issue)
		w.report.UnreadableCandidates = append(w.report.UnreadableCandidates, UnreadableSegment{
			Segment: header.ID, Offset: at, End: next, Detail: decodeErr.Error(),
		})
		return next, false, nil
	}
	w.report.ReadableSegments++
	first, last := segment.Points[0].Sample, segment.Points[len(segment.Points)-1].Sample
	if previous, ok := w.clocks[first.Clock]; ok {
		if checkErr := model.CheckNext(previous, first); checkErr != nil {
			issue := newIssue(at, header.ID, "clock-sequence", checkErr, true)
			issue.End = next
			w.report.add(issue)
			w.report.UnreadableCandidates = append(w.report.UnreadableCandidates, UnreadableSegment{
				Segment: header.ID, Offset: at, End: next, Detail: checkErr.Error(),
			})
			return next, false, nil
		}
	}
	w.clocks[first.Clock] = last
	emitMatching(segment, w.want, w.opts.Filter, w.report, emit)
	return next, false, nil
}

func (w *locateWalk) resync(at int64, cause error) (int64, bool, error) {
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
		w.report.add(issue)
		followup := newIssue(at+1, 0, "resync", err, true)
		followup.End = w.extent
		if w.scanRemaining == 0 {
			followup.Detail += ". No scan bytes remain"
		}
		w.report.add(followup)
		// The skipped span held an unknown number of candidate segments.
		w.report.UnreadableCandidates = append(w.report.UnreadableCandidates, UnreadableSegment{
			Offset: at, End: w.extent, Detail: "lost frame boundary; " + err.Error(),
		})
		if isStop(err) {
			return 0, false, err
		}
		return 0, true, nil
	}
	issue.End = found
	w.report.add(issue)
	w.report.UnreadableCandidates = append(w.report.UnreadableCandidates, UnreadableSegment{
		Offset: at, End: found, Detail: "unreadable frame before resync: " + cause.Error(),
	})
	return found, false, nil
}

func (w *locateWalk) confirmSample(at int64, h framing.FrameHeader) (bool, error) {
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

func (w *locateWalk) confirmBoundary(at int64, h framing.FrameHeader) (bool, error) {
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

func (w *locateWalk) probe(at int64, h framing.FrameHeader, maxBytes uint32) ([]byte, error) {
	if h.Bytes > maxBytes {
		return nil, nil
	}
	if uint64(h.Bytes) > maxSpeculativeBytes {
		return nil, framing.ErrScanLimit
	}
	body, err := w.session.Body(at, h, maxBytes)
	if isStop(err) {
		return nil, err
	}
	return body, nil
}
