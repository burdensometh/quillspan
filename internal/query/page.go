package query

import (
	"container/heap"
	"context"
	"errors"
	"slices"

	"quillspan/internal/archive"
	"quillspan/internal/index"
	"quillspan/internal/model"
)

// PageReport describes one resume batch.
type PageReport struct {
	Report            Report `json:"report"`
	Done              bool   `json:"done"`
	NextCursor        string `json:"next_cursor,omitempty"`
	SkippedSegments   uint64 `json:"skipped_segments,omitempty"`
	RevisitedSegments uint64 `json:"revisited_segments,omitempty"`
}

// Page reads one bounded batch in the selection's order. An empty token starts
// at the beginning; a token returned by a previous batch continues immediately
// after its last emitted point. The token is valid only for the same archive,
// order and filter. Concatenating the rows of successive batches yields the
// same point sequence as one complete ordered read, with each point's physical
// origin (segment and in-segment row) preserved.
func Page(ctx context.Context, a *archive.Archive, selection Selection, token string, send func(model.Point) error) (PageReport, error) {
	var out PageReport
	if err := selection.validate(); err != nil {
		return out, err
	}
	identity := a.Identity()
	var cursor Cursor
	if token != "" {
		decoded, err := decodeCursor(token, identity, selection.Order, selection.Options.Filter)
		if err != nil {
			return out, err
		}
		cursor = decoded
	}
	resuming := !cursor.IsZero()
	if resuming && !a.DirectoryUsable() {
		return out, errors.New("resume cursor requires a usable directory")
	}

	cursorObj, base, err := a.SelectSegments(ctx, selection.Options)
	if err != nil {
		return out, err
	}
	entries := cursorObj.Entries()

	consumed := map[uint64]struct{}{}
	if resuming {
		for _, id := range cursor.payload.Consumed {
			consumed[id] = struct{}{}
		}
	}
	// Directory-level skip: discard entries whose whole segment is provably at
	// or before the cursor from metadata alone, plus segments the prior batch
	// fully drained (recorded even when they share the cursor's instant).
	start := 0
	if resuming {
		for start < len(entries) {
			e := entries[start]
			if _, ok := consumed[e.ID]; ok {
				start++
				continue
			}
			if entryBefore(e, selection.Order, cursor.payload.Last) {
				start++
				continue
			}
			break
		}
	}
	cursorObj.Skip(start)
	candidates := entries[start:]

	m := &merger{
		order: selection.Order, limit: selection.Limit, filter: selection.Options.Filter,
		resuming: resuming, cursor: cursor, send: send, skipped: uint64(start),
	}
	if resuming {
		m.mark = cursor.payload.Last
		m.hasMark = true
	}
	if err := m.run(ctx, cursorObj, candidates); err != nil {
		return out, err
	}

	metrics := cursorObj.Metrics()
	base.IO = metrics.IO
	base.Directory = metrics.Directory
	base.SkippedSegments = m.skipped
	base.VisitedSegments = m.opened
	base.SelectedSegments = m.opened
	base.PublishedSamples = m.matched
	base.Complete = true
	out.Report.Scan = base
	out.Report.Matched = m.matched
	out.Report.Output = m.emitted
	out.SkippedSegments = m.skipped
	out.RevisitedSegments = m.revisited
	out.Report.Truncated = m.remaining
	// A cursor is only useful while more eligible points remain. A finished
	// batch returns none, so retrying the last cursor yields an empty done page.
	if m.remaining && m.last != nil {
		last := positionOf(*m.last)
		// Carry only drained segments that directory metadata cannot already
		// prove past the cursor. Segments entryBefore covers are dropped, which
		// keeps the credential bounded regardless of how many batches have run.
		bounded := make([]uint64, 0, len(m.drained))
		for _, e := range entries {
			if _, ok := m.drained[e.ID]; !ok {
				continue
			}
			if !entryBefore(e, selection.Order, last) {
				bounded = append(bounded, e.ID)
			}
		}
		next, err := encodeCursor(selection.Order, identity, selection.Options.Filter, last, bounded)
		if err != nil {
			return out, err
		}
		out.NextCursor = next.Encode()
	}
	out.Done = !m.remaining
	return out, nil
}

type streamItem struct {
	point    model.Point
	segIndex int
}

type mergeHeap struct {
	items []streamItem
	order Order
}

func (h mergeHeap) Len() int { return len(h.items) }
func (h mergeHeap) Less(i, j int) bool {
	return compareOrder(h.order, h.items[i].point, h.items[j].point) < 0
}
func (h mergeHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *mergeHeap) Push(x any)   { h.items = append(h.items, x.(streamItem)) }
func (h *mergeHeap) Pop() any {
	old := h.items
	n := len(old)
	it := old[n-1]
	h.items = old[:n-1]
	return it
}

type merger struct {
	order    Order
	limit    int
	filter   model.Filter
	resuming bool
	cursor   Cursor
	send     func(model.Point) error

	mark    cursorPosition
	hasMark bool

	heap      mergeHeap
	opened    uint64
	skipped   uint64
	emitted   uint64
	matched   uint64
	revisited uint64
	remaining bool
	last      *model.Point
	drained   map[uint64]struct{}
}

type segmentQueue struct {
	points []model.Point
	entry  index.Entry
}

// run merges the candidate segments' eligible points in the requested total
// order. The resume cursor stays fixed within a batch: a point is eligible
// only when strictly after it.
//
// Segments open in physical order and their points merge through a heap of
// per-stream heads, yielding global order even when one projected instant
// interleaves across segments. Once the buffered eligible points cover the
// batch's remaining slots, the exact cutoff (the key occupying the last slot)
// is known; every later segment whose directory first-bound is past the cutoff
// is then left unopened for the next batch. Bodies read per batch are therefore
// proportional to the point demand and do not grow as more same-instant
// segments are exhausted in earlier batches. Fully consumed segments are
// recorded so the next credential directory-skips them.
func (m *merger) run(ctx context.Context, cur *archive.SegmentCursor, candidates []index.Entry) error {
	m.heap = mergeHeap{order: m.order}
	heap.Init(&m.heap)
	queues := make(map[int]*segmentQueue)
	var eligible uint64

	pushHead := func(segIndex int) {
		q := queues[segIndex]
		if len(q.points) == 0 {
			return
		}
		heap.Push(&m.heap, streamItem{point: q.points[0], segIndex: segIndex})
	}

	openSegment := func(segIndex int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		seg, err := cur.ReadEntry(candidates[segIndex])
		if err != nil {
			return err
		}
		m.opened++
		points := make([]model.Point, 0, len(seg.Points))
		for _, p := range seg.Points {
			// Re-apply the point-level filter: directory selection works at
			// segment granularity, so window edges and ordinal ranges must be
			// enforced per point.
			if !m.filter.Match(p) {
				continue
			}
			if m.hasMark && !m.after(p) {
				continue
			}
			points = append(points, p)
		}
		eligible += uint64(len(points))
		queues[segIndex] = &segmentQueue{points: points, entry: seg.Entry}
		if len(points) == 0 {
			m.revisited++
			if m.drained == nil {
				m.drained = make(map[uint64]struct{})
			}
			m.drained[seg.Entry.ID] = struct{}{}
			return nil
		}
		pushHead(segIndex)
		return nil
	}

	nextSeg := 0
	// cutoffTime is the projected time of the point occupying the batch's last
	// slot. It is fixed once the exact, filter-applied point count of the
	// segments opened so far reaches the batch limit. Segments whose whole time
	// range starts strictly later cannot contribute and are left unopened; the
	// bounded set of segments touching the cutoff time is still read so that
	// points sharing that nanosecond keep their correct total order.
	var cutoffTime int64
	haveCutoff := false

	for nextSeg < len(candidates) || m.heap.Len() > 0 {
		if m.limit != 0 && m.emitted >= uint64(m.limit) {
			break
		}
		if nextSeg < len(candidates) {
			if haveCutoff && m.order == Chronological && candidates[nextSeg].Time.First > cutoffTime {
				m.remaining = true
				nextSeg = len(candidates)
				continue
			}
			if err := openSegment(nextSeg); err != nil {
				return err
			}
			nextSeg++
			if m.limit != 0 && !haveCutoff && m.order == Chronological &&
				eligible >= uint64(m.limit) {
				// The limit-th eligible point is in the segments opened so far.
				// Its time is the largest buffered time at or below the limit.
				cutoffTime = cutoffOfQueues(queues, m.limit)
				haveCutoff = true
			}
			continue
		}
		if m.heap.Len() == 0 {
			break
		}
		top := heap.Pop(&m.heap).(streamItem)
		p := top.point
		m.matched++
		if err := m.send(p); err != nil {
			return err
		}
		m.emitted++
		last := p
		m.last = &last

		q := queues[top.segIndex]
		q.points = q.points[1:]
		if len(q.points) == 0 {
			if m.drained == nil {
				m.drained = make(map[uint64]struct{})
			}
			m.drained[q.entry.ID] = struct{}{}
		} else {
			pushHead(top.segIndex)
		}
	}
	m.remaining = m.remaining || m.emitted < eligible
	return nil
}

// cutoffOfQueues returns the projected time of the limit-th smallest eligible
// point currently held across the open queues, without mutating them.
func cutoffOfQueues(queues map[int]*segmentQueue, limit int) int64 {
	times := make([]int64, 0)
	for _, q := range queues {
		for _, p := range q.points {
			times = append(times, p.Time)
		}
	}
	slices.Sort(times)
	idx := limit - 1
	if idx >= len(times) {
		idx = len(times) - 1
	}
	return times[idx]
}

func (m *merger) after(point model.Point) bool {
	c := m.mark
	switch m.order {
	case Chronological:
		if point.Time != c.Time {
			return point.Time > c.Time
		}
		if point.Clock != c.Clock {
			return point.Clock > c.Clock
		}
		return point.Ordinal > c.Ordinal
	case Identity:
		if point.Clock != c.Clock {
			return point.Clock > c.Clock
		}
		if point.Ordinal != c.Ordinal {
			return point.Ordinal > c.Ordinal
		}
		return model.CompareLocation(point, locationMark(c)) > 0
	case Physical:
		return model.CompareLocation(point, locationMark(c)) > 0
	default:
		return true
	}
}

func locationMark(c cursorPosition) model.Point {
	return model.Point{Source: model.Position{Offset: c.Offset, Segment: c.Segment, Row: c.Row}}
}

// compareOrder orders points according to the requested sort.
func compareOrder(order Order, a, b model.Point) int {
	switch order {
	case Chronological:
		return model.ComparePoint(a, b)
	case Identity:
		if cmp := model.CompareKey(a.Key(), b.Key()); cmp != 0 {
			return cmp
		}
		return model.CompareLocation(a, b)
	case Physical:
		return model.CompareLocation(a, b)
	default:
		return 0
	}
}

// entryBefore decides, using directory metadata alone and without reading the
// segment body, whether every point of the segment is already at or before the
// cursor and therefore never has to be read again.
func entryBefore(e index.Entry, order Order, c cursorPosition) bool {
	switch order {
	case Chronological:
		return e.Time.Last < c.Time
	case Identity:
		if e.Clock < c.Clock {
			return true
		}
		if e.Clock > c.Clock {
			return false
		}
		return e.Ordinal.Last <= c.Ordinal
	case Physical:
		return e.Offset < c.Offset
	default:
		return false
	}
}
