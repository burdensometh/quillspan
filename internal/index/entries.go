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

var le = binary.LittleEndian

type Entry struct {
	ID      uint64             `json:"segment"`
	Offset  int64              `json:"offset"`
	Bytes   uint32             `json:"bytes"`
	Clock   uint32             `json:"clock"`
	Samples uint32             `json:"samples"`
	Time    model.Window       `json:"time"`
	Ordinal model.OrdinalRange `json:"ordinal"`
}

func NewEntry(offset int64, h framing.FrameHeader, summary codec.Summary, clock model.Clock) (Entry, error) {
	window, err := summary.Times(clock)
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		ID: h.ID, Offset: offset, Bytes: uint32(h.Total()), Clock: summary.Clock,
		Samples: summary.Count, Time: window, Ordinal: summary.Ordinals,
	}, nil
}

func (e Entry) End() int64 {
	return e.Offset + int64(e.Bytes)
}

func (e Entry) Matches(filter model.Filter) bool {
	return filter.AcceptClock(e.Clock) && e.Time.Intersects(filter.Window) &&
		(filter.Ordinals == nil || filter.Ordinals.Intersects(e.Ordinal))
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
	if err := e.Time.Validate(); err != nil {
		return err
	}
	if e.Samples == 0 || e.Samples > codec.MaxSamples || e.Ordinal.First > e.Ordinal.Last ||
		e.Ordinal.Last-e.Ordinal.First < uint64(e.Samples-1) {
		return errors.New("entry sample count inconsistent with ordinal interval")
	}
	if e.Samples == 1 && (e.Ordinal.First != e.Ordinal.Last || e.Time.First != e.Time.Last) {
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
		if le.Uint64(buf[8:]) > math.MaxInt64 || le.Uint32(buf[28:]) != 0 {
			return nil, fmt.Errorf("entry %d has invalid address or flags", i)
		}
		e := Entry{
			ID: le.Uint64(buf), Offset: int64(le.Uint64(buf[8:])), Bytes: le.Uint32(buf[16:]),
			Clock: le.Uint32(buf[20:]), Samples: le.Uint32(buf[24:]),
			Time:    model.Window{First: int64(le.Uint64(buf[32:])), Last: int64(le.Uint64(buf[40:]))},
			Ordinal: model.OrdinalRange{First: le.Uint64(buf[48:]), Last: le.Uint64(buf[56:])},
		}
		if err := validateEntry(e, start, end, cat); err != nil {
			return nil, fmt.Errorf("entry %d: %w", i, err)
		}
		if e.ID != firstID+uint64(i) || e.Offset != at {
			return nil, fmt.Errorf("entry %d does not continue directory extent", i)
		}
		if prior, ok := priorClock[e.Clock]; ok && (e.Ordinal.First <= prior.Ordinal.Last || e.Time.First < prior.Time.Last) {
			return nil, fmt.Errorf("entry %d does not advance clock %d", i, e.Clock)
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
	Time    model.Window       `json:"time"`
	Ordinal model.OrdinalRange `json:"ordinal"`
}

func summarize(entries []Entry) []ClockBounds {
	bounds := make(map[uint32]ClockBounds)
	for _, e := range entries {
		if span, ok := bounds[e.Clock]; ok {
			span.Time = span.Time.Union(e.Time)
			span.Ordinal.First = min(span.Ordinal.First, e.Ordinal.First)
			span.Ordinal.Last = max(span.Ordinal.Last, e.Ordinal.Last)
			bounds[e.Clock] = span
		} else {
			bounds[e.Clock] = ClockBounds{Clock: e.Clock, Time: e.Time, Ordinal: e.Ordinal}
		}
	}
	list := make([]ClockBounds, 0, len(bounds))
	for _, span := range bounds {
		list = append(list, span)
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
