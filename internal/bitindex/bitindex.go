// Package bitindex stores, per data segment, the exact binary64 representations
// present in that segment. A point retains its complete 64-bit pattern, so
// positive zero (0x000...), negative zero (0x800...) and NaNs with different
// payloads are distinct entries. The index never decodes value lanes itself:
// it is built from already reconstructed samples.
//
// The index lives in a sidecar file rather than inside the immutable archive,
// so archives sealed before this feature existed can gain an index without
// repacking. Every structural block carries a CRC-32C so a damaged sidecar is
// rejected rather than trusted.
package bitindex

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"

	"quillspan/internal/model"
)

const (
	// sidecarMagic marks a QuillSpan bit-pattern sidecar.
	sidecarMagic = "QSPBIDX1"
	magicBytes   = 8
	headerBytes  = 48
	// recordBytes: segment id (8), envelope offset (8), frame bytes (4),
	// clock (4), samples (4), pattern count (4), flags (1), reserved (3).
	recordBytes = 36
	// entryBytes is one dictionary entry: pattern id (4) plus the raw uint64.
	entryBytes = 12
	// maxPatterns bounds the dictionary and the per-segment id list. Segments
	// with more distinct representations are marked overflow and stay
	// candidates for every lookup.
	maxPatterns = 1 << 16
	// maxRecorded keeps ordinary segments compact. High-cardinality segments
	// overflow instead of carrying a long list.
	maxRecorded  = 256
	flagOverflow = 1
	flagMissing  = 2
)

var le = binary.LittleEndian

var crcTable = crc32.MakeTable(crc32.Castagnoli)

func checksum(data []byte) uint32 {
	return crc32.Checksum(data, crcTable)
}

// SegmentRecord describes one data segment's value inventory.
type SegmentRecord struct {
	Segment uint64
	Offset  int64
	Bytes   uint32
	Clock   uint32
	Samples uint32
	// Patterns holds segment-local dictionary ids when Overflow is false.
	Patterns []uint32
	// Overflow means the segment held more distinct representations than the
	// index records; it must be read for every bit-pattern lookup.
	Overflow bool
	// Missing means the segment could not be decoded while building the index.
	// Its value inventory is unknown, so it is a mandatory candidate and a
	// lookup that cannot read it may be incomplete.
	Missing bool
}

// Index is an in-memory bit-pattern index for one archive.
type Index struct {
	segments   []SegmentRecord
	missing    map[uint64]struct{}
	dictionary []uint64
	byPattern  map[uint64]uint32
}

// Stats summarises an index for reports.
type Stats struct {
	Segments         uint32 `json:"segments"`
	IndexedSegments  uint32 `json:"indexed_segments"`
	MissingSegments  uint32 `json:"missing_segments"`
	OverflowSegments uint32 `json:"overflow_segments"`
	DistinctPatterns uint32 `json:"distinct_patterns"`
	Bytes            int64  `json:"sidecar_bytes"`
}

func (ix *Index) Stats(sidecarBytes int64) Stats {
	var overflow, indexed uint32
	for _, rec := range ix.segments {
		if rec.Missing {
			continue
		}
		indexed++
		if rec.Overflow {
			overflow++
		}
	}
	return Stats{
		Segments:         uint32(len(ix.segments)),
		IndexedSegments:  indexed,
		MissingSegments:  uint32(len(ix.missing)),
		OverflowSegments: overflow,
		DistinctPatterns: uint32(len(ix.dictionary)),
		Bytes:            sidecarBytes,
	}
}

// Segments returns the indexed records in physical (ascending segment id) order.
func (ix *Index) Segments() []SegmentRecord {
	return slices.Clone(ix.segments)
}

// Missing returns the ids of segments whose inventory could not be recorded.
func (ix *Index) Missing() []uint64 {
	out := make([]uint64, 0, len(ix.missing))
	for id := range ix.missing {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// Lookup classifies every indexed segment for a set of wanted raw patterns.
// Candidate segment ids are returned in ascending order. A segment is a
// candidate when it is missing, marked overflow, or its dictionary contains
// any wanted pattern. ok is false when at least one wanted pattern is absent
// from the global dictionary, which only matters for callers counting
// exclusions.
func (ix *Index) Lookup(want map[uint64]struct{}) (candidates []uint64, ok bool) {
	ok = true
	for pattern := range want {
		if _, present := ix.byPattern[pattern]; !present {
			ok = false
		}
	}
	for _, rec := range ix.segments {
		if rec.Missing || rec.Overflow {
			candidates = append(candidates, rec.Segment)
			continue
		}
		hit := false
		for _, id := range rec.Patterns {
			if _, wanted := want[ix.dictionary[id]]; wanted {
				hit = true
				break
			}
		}
		if hit {
			candidates = append(candidates, rec.Segment)
		}
	}
	return candidates, ok
}

// Record finds the record for a segment id.
func (ix *Index) Record(segment uint64) (SegmentRecord, bool) {
	idx := int(segment - 1)
	if idx < 0 || idx >= len(ix.segments) || ix.segments[idx].Segment != segment {
		return SegmentRecord{}, false
	}
	return ix.segments[idx], true
}

// Builder accumulates segments and freezes an Index. Segments may be
// registered in any order (a physical pass reports failures after the fact);
// Build sorts the records and verifies the ids are unique and contiguous.
type Builder struct {
	records    map[uint64]SegmentRecord
	dictionary []uint64
	byPattern  map[uint64]uint32
}

// NewBuilder starts an empty index builder.
func NewBuilder() *Builder {
	return &Builder{records: make(map[uint64]SegmentRecord), byPattern: make(map[uint64]uint32)}
}

// Add records one decoded segment. Points must come from the segment identified
// by the arguments, in row order.
func (b *Builder) Add(segment uint64, offset int64, frameBytes uint32, clock uint32, points []model.Point) error {
	if segment == 0 {
		return errors.New("bitindex: segment id zero is reserved")
	}
	if _, exists := b.records[segment]; exists {
		return fmt.Errorf("bitindex: segment %d recorded more than once", segment)
	}
	if len(points) == 0 {
		return errors.New("bitindex: cannot index an empty segment")
	}
	rec := SegmentRecord{Segment: segment, Offset: offset, Bytes: frameBytes, Clock: clock, Samples: uint32(len(points))}
	distinct := make(map[uint64]struct{}, len(points))
	for _, p := range points {
		distinct[p.Bits] = struct{}{}
	}
	if len(distinct) > maxRecorded {
		rec.Overflow = true
		b.records[segment] = rec
		return nil
	}
	patterns := make([]uint64, 0, len(distinct))
	for pattern := range distinct {
		patterns = append(patterns, pattern)
	}
	slices.Sort(patterns)
	rec.Patterns = make([]uint32, 0, len(patterns))
	for _, pattern := range patterns {
		id, known := b.byPattern[pattern]
		if !known {
			if len(b.dictionary) >= maxPatterns {
				return errors.New("bitindex: global pattern dictionary exhausted")
			}
			id = uint32(len(b.dictionary))
			b.byPattern[pattern] = id
			b.dictionary = append(b.dictionary, pattern)
		}
		rec.Patterns = append(rec.Patterns, id)
	}
	b.records[segment] = rec
	return nil
}

// MarkMissing records a segment that could not be decoded so that later
// lookups treat it as a mandatory candidate.
func (b *Builder) MarkMissing(segment uint64, offset int64, frameBytes uint32) error {
	if segment == 0 {
		return errors.New("bitindex: segment id zero is reserved")
	}
	if _, exists := b.records[segment]; exists {
		return fmt.Errorf("bitindex: segment %d recorded more than once", segment)
	}
	b.records[segment] = SegmentRecord{
		Segment: segment, Offset: offset, Bytes: frameBytes, Missing: true,
	}
	return nil
}

// Build freezes the accumulated records into an immutable Index. Segment ids
// must span 1..N with no gaps or duplicates.
func (b *Builder) Build() (*Index, error) {
	ids := make([]uint64, 0, len(b.records))
	for id := range b.records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	records := make([]SegmentRecord, 0, len(ids))
	missing := make(map[uint64]struct{})
	for i, id := range ids {
		if id != uint64(i+1) {
			return nil, fmt.Errorf("bitindex: segment ids are not contiguous: expected %d, found %d", i+1, id)
		}
		rec := b.records[id]
		records = append(records, rec)
		if rec.Missing {
			missing[id] = struct{}{}
		}
	}
	dictionary := slices.Clone(b.dictionary)
	byPattern := make(map[uint64]uint32, len(dictionary))
	for id, pattern := range dictionary {
		byPattern[pattern] = uint32(id)
	}
	return &Index{segments: records, missing: missing, dictionary: dictionary, byPattern: byPattern}, nil
}
