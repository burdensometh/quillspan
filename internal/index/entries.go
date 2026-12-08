package index

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"quillspan/internal/codec"
	"quillspan/internal/framing"
	"quillspan/internal/model"
)

const (
	EntryBytes  = 64
	LeafEntries = 64
	MaxPages    = framing.MaxSegments / LeafEntries
	listHeader  = 8
)

// Entry flag bits occupy the four structural reserved bytes at entry offset
// 28. Archives written by the original revision leave the field zero, which
// means every sample projects to a signed int64 time.
const (
	// EntryFlagHasUntimed marks a segment containing at least one sample whose
	// Origin+Tick*Step projection is outside the signed 64-bit range.
	EntryFlagHasUntimed uint32 = 1 << 0
	// EntryFlagAllUntimed marks a segment in which no sample projects. The
	// two projected-time bound fields are then canonical zero.
	EntryFlagAllUntimed uint32 = 1 << 1
	EntryFlagMask              = EntryFlagHasUntimed | EntryFlagAllUntimed
)

// ClockBound flag bits reuse the entry vocabulary when a page's per-clock
// bounds are aggregated.
const ClockBoundMask = EntryFlagMask

var le = binary.LittleEndian

type Entry struct {
	ID      uint64             `json:"segment"`
	Offset  int64              `json:"offset"`
	Bytes   uint32             `json:"bytes"`
	Clock   uint32             `json:"clock"`
	Samples uint32             `json:"samples"`
	Flags   uint32             `json:"flags,omitempty"`
	Time    model.Window       `json:"time"`
	Ordinal model.OrdinalRange `json:"ordinal"`
}

// AllUntimed reports that the entry carries no projectable common-time span.
func (e Entry) AllUntimed() bool {
	return e.Flags&EntryFlagAllUntimed != 0
}

func NewEntry(offset int64, h framing.FrameHeader, summary codec.Summary, clock model.Clock, samples []model.Sample) (Entry, error) {
	if clock.ID != summary.Clock {
		return Entry{}, errors.New("clock id differs from segment")
	}
	span, timed, untimed := clock.ProjectSpan(samples)
	entry := Entry{
		ID: h.ID, Offset: offset, Bytes: uint32(h.Total()), Clock: summary.Clock,
		Samples: summary.Count, Time: span, Ordinal: summary.Ordinals,
	}
	switch {
	case untimed == 0:
		// All rows project; flags stay zero for byte compatibility with the
		// original directory encoding.
	case timed == 0:
		entry.Flags = EntryFlagHasUntimed | EntryFlagAllUntimed
		entry.Time = model.Window{}
	default:
		entry.Flags = EntryFlagHasUntimed
	}
	return entry, nil
}

func (e Entry) End() int64 {
	return e.Offset + int64(e.Bytes)
}

func (e Entry) Matches(filter model.Filter) bool {
	if !filter.AcceptClock(e.Clock) {
		return false
	}
	if filter.Ordinals != nil && !filter.Ordinals.Intersects(e.Ordinal) {
		return false
	}
	if e.AllUntimed() {
		// A segment with no projectable span can only satisfy reads that
		// explicitly keep untimed points (bare, identity or ordinal reads).
		return filter.AllowUntimed
	}
	return e.Time.Intersects(filter.Window)
}

func validateEntry(e Entry, start, end int64, cat model.Catalog) error {
	if e.ID == 0 || e.ID > framing.MaxSegments ||
		e.Offset < start || e.Offset > end || int64(e.Bytes) > end-e.Offset ||
		e.Bytes < framing.FrameBytes+codec.PrefixBytes ||
		e.Bytes > framing.FrameBytes+codec.MaxBytes {
		return errors.New("entry extent or segment id invalid")
	}
	if _, ok := cat.ByID(e.Clock); !ok {
		return fmt.Errorf("entry names unknown clock %d", e.Clock)
	}
	if e.Flags&^EntryFlagMask != 0 {
		return errors.New("entry has unrecognized time flags")
	}
	if e.Flags&EntryFlagAllUntimed != 0 && e.Flags&EntryFlagHasUntimed == 0 {
		return errors.New("all-untimed entry must also set the has-untimed flag")
	}
	if e.AllUntimed() && e.Time != (model.Window{}) {
		return errors.New("all-untimed entry must use canonical zero time bounds")
	}
	if err := e.Time.Validate(); err != nil {
		return err
	}
	if e.Samples == 0 || e.Samples > codec.MaxSamples || e.Ordinal.First > e.Ordinal.Last ||
		e.Ordinal.Last-e.Ordinal.First < uint64(e.Samples-1) {
		return errors.New("entry sample count inconsistent with ordinal interval")
	}
	if e.Samples == 1 && (e.Ordinal.First != e.Ordinal.Last || (!e.AllUntimed() && e.Time.First != e.Time.Last)) {
		return errors.New("singleton entry interval is not a point")
	}
	return nil
}

func encodeEntries(entries []Entry) []byte {
	data := make([]byte, listHeader+len(entries)*EntryBytes)
	le.PutUint32(data, uint32(len(entries)))
	le.PutUint16(data[4:], EntryBytes)
	for i, e := range entries {
		buf := data[listHeader+i*EntryBytes:]
		le.PutUint64(buf, e.ID)
		le.PutUint64(buf[8:], uint64(e.Offset))
		le.PutUint32(buf[16:], e.Bytes)
		le.PutUint32(buf[20:], e.Clock)
		le.PutUint32(buf[24:], e.Samples)
		le.PutUint32(buf[28:], e.Flags)
		le.PutUint64(buf[32:], uint64(e.Time.First))
		le.PutUint64(buf[40:], uint64(e.Time.Last))
		le.PutUint64(buf[48:], e.Ordinal.First)
		le.PutUint64(buf[56:], e.Ordinal.Last)
	}
	return data
}

func decodeEntries(data []byte, maxCount int, firstID uint64, start, end int64, cat model.Catalog) ([]Entry, error) {
	if len(data) < listHeader || le.Uint16(data[4:]) != EntryBytes || le.Uint16(data[6:]) != 0 {
		return nil, errors.New("invalid entry list header")
	}
	count := le.Uint32(data)
	if count > uint32(maxCount) || uint64(len(data)) != listHeader+uint64(count)*EntryBytes {
		return nil, errors.New("entry list count differs from payload")
	}
	entries := make([]Entry, count)
	at := start
	priorClock := make(map[uint32]Entry)
	for i := range entries {
		buf := data[listHeader+i*EntryBytes : listHeader+(i+1)*EntryBytes]
		if le.Uint64(buf[8:]) > math.MaxInt64 {
			return nil, fmt.Errorf("entry %d has invalid address", i)
		}
		e := Entry{
			ID: le.Uint64(buf), Offset: int64(le.Uint64(buf[8:])), Bytes: le.Uint32(buf[16:]),
			Clock: le.Uint32(buf[20:]), Samples: le.Uint32(buf[24:]), Flags: le.Uint32(buf[28:]),
			Time:    model.Window{First: int64(le.Uint64(buf[32:])), Last: int64(le.Uint64(buf[40:]))},
			Ordinal: model.OrdinalRange{First: le.Uint64(buf[48:]), Last: le.Uint64(buf[56:])},
		}
		if err := validateEntry(e, start, end, cat); err != nil {
			return nil, fmt.Errorf("entry %d: %w", i, err)
		}
		if e.ID != firstID+uint64(i) || e.Offset != at {
			return nil, fmt.Errorf("entry %d does not continue directory extent", i)
		}
		if prior, ok := priorClock[e.Clock]; ok {
			ordinalRollback := e.Ordinal.First <= prior.Ordinal.Last
			timeRollback := !e.AllUntimed() && !prior.AllUntimed() && e.Time.First < prior.Time.Last
			if ordinalRollback || timeRollback {
				return nil, fmt.Errorf("entry %d does not advance clock %d", i, e.Clock)
			}
		}
		priorClock[e.Clock] = e
		at = e.End()
		entries[i] = e
	}
	if at != end {
		return nil, errors.New("entry list does not cover declared extent")
	}
	return entries, nil
}

type ClockBounds struct {
	Clock   uint32             `json:"clock"`
	Flags   uint32             `json:"flags,omitempty"`
	Time    model.Window       `json:"time"`
	Ordinal model.OrdinalRange `json:"ordinal"`
}

// AllUntimed reports that every entry for this clock in the summarized page
// lacks a projectable common time.
func (b ClockBounds) AllUntimed() bool {
	return b.Flags&EntryFlagAllUntimed != 0
}

type clockAccumulator struct {
	bounds  ClockBounds
	hasTime bool
}

func summarize(entries []Entry) []ClockBounds {
	bounds := make(map[uint32]*clockAccumulator)
	for _, e := range entries {
		acc, ok := bounds[e.Clock]
		if !ok {
			acc = &clockAccumulator{bounds: ClockBounds{Clock: e.Clock, Ordinal: e.Ordinal}}
			bounds[e.Clock] = acc
		}
		acc.bounds.Ordinal.First = min(acc.bounds.Ordinal.First, e.Ordinal.First)
		acc.bounds.Ordinal.Last = max(acc.bounds.Ordinal.Last, e.Ordinal.Last)
		acc.bounds.Flags |= e.Flags & EntryFlagMask
		if !e.AllUntimed() {
			if acc.hasTime {
				acc.bounds.Time = acc.bounds.Time.Union(e.Time)
			} else {
				acc.bounds.Time = e.Time
				acc.hasTime = true
			}
		}
	}
	list := make([]ClockBounds, 0, len(bounds))
	for _, acc := range bounds {
		if !acc.hasTime {
			acc.bounds.Flags |= EntryFlagAllUntimed
			acc.bounds.Time = model.Window{}
		} else {
			// The aggregate span covers at least one projectable entry, so the
			// all-untimed marker must not describe the clock's page span.
			acc.bounds.Flags &^= EntryFlagAllUntimed
		}
		list = append(list, acc.bounds)
	}
	slices.SortFunc(list, func(a, b ClockBounds) int {
		if a.Clock < b.Clock {
			return -1
		}
		if a.Clock > b.Clock {
			return 1
		}
		return 0
	})
	return list
}
