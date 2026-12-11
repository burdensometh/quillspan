package bitindex

import (
	"errors"
	"fmt"

	"quillspan/internal/framing"
)

// Sidecar layout, all integers little-endian:
//
//	header (48 bytes)
//	  0  8 bytes ASCII QSPBIDX1
//	  8  uint32 format version (1)
//	  12 uint32 segment record count
//	  16 uint32 global pattern count
//	  20 uint64 archive size in bytes
//	  28 uint32 archive data-end offset
//	  32 uint32 archive segment count
//	  36 uint32 CRC-32C of the preceding 36 header bytes
//	  40 uint32 CRC-32C of the whole body that follows
//	  44 four reserved zero bytes
//	body:
//	  fixed segment records, recordBytes each
//	  packed segment-local id lists, uint32 ids back-to-back (empty for overflow)
//	  dictionary entries, entryBytes each (uint32 id + uint64 pattern)
//
// Each fixed record stores its id-list length, so the packed region is read
// sequentially. The body and header CRCs detect truncation and tampering; the
// archive identity fields bind a sidecar to exactly one archive file.
const formatVersion uint32 = 1

// Identity binds a sidecar to a specific archive, taken from its footer.
type Identity struct {
	ArchiveSize int64
	DataEnd     int64
	Segments    uint32
}

func encodeHeader(identity Identity, segmentCount, patternCount uint32, bodyCRC uint32) []byte {
	data := make([]byte, headerBytes)
	copy(data, sidecarMagic)
	le.PutUint32(data[8:], formatVersion)
	le.PutUint32(data[12:], segmentCount)
	le.PutUint32(data[16:], patternCount)
	le.PutUint64(data[20:], uint64(identity.ArchiveSize))
	le.PutUint32(data[28:], uint32(identity.DataEnd))
	le.PutUint32(data[32:], identity.Segments)
	le.PutUint32(data[36:], checksum(data[:36]))
	le.PutUint32(data[40:], bodyCRC)
	return data
}

// Encode serialises an index for the given archive identity.
func (ix *Index) Encode(identity Identity) ([]byte, error) {
	if len(ix.segments) != int(identity.Segments) {
		return nil, fmt.Errorf("bitindex: index has %d segments but archive declares %d", len(ix.segments), identity.Segments)
	}
	if len(ix.dictionary) > maxPatterns {
		return nil, errors.New("bitindex: dictionary too large")
	}
	if identity.DataEnd < 0 || identity.DataEnd > 0xffffffff {
		return nil, errors.New("bitindex: archive data end exceeds 32-bit sidecar field")
	}
	listIDs := 0
	for _, rec := range ix.segments {
		if rec.Overflow || rec.Missing {
			continue
		}
		listIDs += len(rec.Patterns)
	}
	body := make([]byte, 0, len(ix.segments)*recordBytes+listIDs*4+len(ix.dictionary)*entryBytes)

	// Fixed records.
	for _, rec := range ix.segments {
		buf := make([]byte, recordBytes)
		le.PutUint64(buf, rec.Segment)
		le.PutUint64(buf[8:], uint64(rec.Offset))
		le.PutUint32(buf[16:], rec.Bytes)
		le.PutUint32(buf[20:], rec.Clock)
		le.PutUint32(buf[24:], rec.Samples)
		var flags byte
		if rec.Overflow {
			flags |= flagOverflow
		}
		if rec.Missing {
			flags |= flagMissing
		}
		if rec.Missing {
			if len(rec.Patterns) != 0 {
				return nil, errors.New("bitindex: missing segment carries a pattern list")
			}
		} else if rec.Overflow {
			if len(rec.Patterns) != 0 {
				return nil, errors.New("bitindex: overflow segment carries a pattern list")
			}
		} else {
			if len(rec.Patterns) > maxRecorded {
				return nil, errors.New("bitindex: segment pattern list too long")
			}
			le.PutUint32(buf[28:], uint32(len(rec.Patterns)))
		}
		buf[32] = flags
		body = append(body, buf...)
	}

	// Packed segment-local id lists.
	for _, rec := range ix.segments {
		for _, id := range rec.Patterns {
			body = le.AppendUint32(body, id)
		}
	}

	// Dictionary.
	for id, pattern := range ix.dictionary {
		buf := make([]byte, entryBytes)
		le.PutUint32(buf, uint32(id))
		le.PutUint64(buf[4:], pattern)
		body = append(body, buf...)
	}

	header := encodeHeader(identity, uint32(len(ix.segments)), uint32(len(ix.dictionary)), checksum(body))
	return append(header, body...), nil
}

// Decode parses a sidecar and verifies it matches the given archive identity.
func Decode(data []byte, identity Identity) (*Index, error) {
	if len(data) < headerBytes {
		return nil, errors.New("bitindex: sidecar shorter than header")
	}
	if string(data[:magicBytes]) != sidecarMagic {
		return nil, errors.New("bitindex: sidecar signature absent")
	}
	if le.Uint32(data[36:]) != checksum(data[:36]) {
		return nil, errors.New("bitindex: sidecar header checksum differs")
	}
	if le.Uint32(data[8:]) != formatVersion {
		return nil, fmt.Errorf("bitindex: unsupported sidecar version %d", le.Uint32(data[8:]))
	}
	segmentCount := le.Uint32(data[12:])
	patternCount := le.Uint32(data[16:])
	if uint64(segmentCount) > framing.MaxSegments || patternCount > maxPatterns {
		return nil, errors.New("bitindex: sidecar counts exceed format limits")
	}
	body := data[headerBytes:]
	fixedSize := uint64(segmentCount) * recordBytes
	if uint64(len(body)) < fixedSize {
		return nil, errors.New("bitindex: sidecar length does not fit declared segment records")
	}
	listIDs := 0
	for i := uint32(0); i < segmentCount; i++ {
		listIDs += int(le.Uint32(body[i*recordBytes+28:]))
	}
	want := fixedSize + uint64(listIDs)*4 + uint64(patternCount)*entryBytes
	if uint64(len(body)) != want {
		return nil, errors.New("bitindex: sidecar length does not match declared counts")
	}
	if le.Uint32(data[40:]) != checksum(body) {
		return nil, errors.New("bitindex: sidecar body checksum differs")
	}
	got := Identity{
		ArchiveSize: int64(le.Uint64(data[20:])),
		DataEnd:     int64(le.Uint32(data[28:])),
		Segments:    le.Uint32(data[32:]),
	}
	if got != identity {
		return nil, errors.New("bitindex: sidecar belongs to a different archive")
	}
	ix := &Index{
		segments:   make([]SegmentRecord, segmentCount),
		missing:    make(map[uint64]struct{}),
		dictionary: make([]uint64, patternCount),
		byPattern:  make(map[uint64]uint32, patternCount),
	}
	cursor := 0
	for i := range ix.segments {
		buf := body[cursor : cursor+recordBytes]
		cursor += recordBytes
		rec := SegmentRecord{
			Segment: le.Uint64(buf),
			Offset:  int64(le.Uint64(buf[8:])),
			Bytes:   le.Uint32(buf[16:]),
			Clock:   le.Uint32(buf[20:]),
			Samples: le.Uint32(buf[24:]),
		}
		count := le.Uint32(buf[28:])
		flags := buf[32]
		if flags&^(flagOverflow|flagMissing) != 0 {
			return nil, fmt.Errorf("bitindex: segment %d has unknown flags", i+1)
		}
		if rec.Segment != uint64(i+1) {
			return nil, fmt.Errorf("bitindex: segment record %d is out of sequence", i+1)
		}
		if flags&flagMissing != 0 {
			if count != 0 {
				return nil, fmt.Errorf("bitindex: missing segment %d carries a pattern list", i+1)
			}
			rec.Missing = true
			ix.missing[rec.Segment] = struct{}{}
		} else if flags&flagOverflow != 0 {
			if count != 0 {
				return nil, fmt.Errorf("bitindex: overflow segment %d carries a pattern list", i+1)
			}
			rec.Overflow = true
		} else if count > maxRecorded {
			return nil, fmt.Errorf("bitindex: segment %d pattern list too long", i+1)
		}
		ix.segments[i] = rec
	}

	// Packed id lists, read in the same segment order as the fixed records.
	listStart := int(segmentCount) * recordBytes
	cursor = listStart
	for i := range ix.segments {
		n := int(le.Uint32(body[i*recordBytes+28:]))
		rec := &ix.segments[i]
		if n == 0 {
			rec.Patterns = nil
			continue
		}
		rec.Patterns = make([]uint32, n)
		for j := 0; j < n; j++ {
			rec.Patterns[j] = le.Uint32(body[cursor:])
			cursor += 4
		}
	}

	// Dictionary.
	for i := uint32(0); i < patternCount; i++ {
		buf := body[cursor : cursor+entryBytes]
		cursor += entryBytes
		id := le.Uint32(buf)
		if int(id) >= len(ix.dictionary) {
			return nil, errors.New("bitindex: dictionary id out of range")
		}
		pattern := le.Uint64(buf[4:])
		if _, dup := ix.byPattern[pattern]; dup {
			return nil, errors.New("bitindex: duplicate dictionary pattern")
		}
		ix.dictionary[id] = pattern
		ix.byPattern[pattern] = id
	}
	if cursor != len(body) {
		return nil, errors.New("bitindex: unconsumed sidecar bytes")
	}

	// Validate every id list references the dictionary and holds no duplicate.
	for i, rec := range ix.segments {
		seen := make(map[uint32]struct{}, len(rec.Patterns))
		for _, id := range rec.Patterns {
			if int(id) >= len(ix.dictionary) {
				return nil, fmt.Errorf("bitindex: segment %d references missing dictionary id %d", i+1, id)
			}
			if _, dup := seen[id]; dup {
				return nil, fmt.Errorf("bitindex: segment %d repeats dictionary id %d", i+1, id)
			}
			seen[id] = struct{}{}
		}
	}
	return ix, nil
}
