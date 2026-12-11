package query

import (
	"testing"

	"quillspan/internal/archive"
	"quillspan/internal/index"
	"quillspan/internal/model"
)

func testIdentity() archive.Identity {
	return archive.Identity{
		Revision: 2, Size: 1024, DataStart: 85, DataEnd: 900, Root: 950,
		Segments: 12, CatalogDigest: "abc123",
	}
}

func TestCursorRoundTripAndBinding(t *testing.T) {
	id := testIdentity()
	filter := archive.DefaultOptions().Filter
	last := cursorPosition{Time: 7, Clock: 1, Ordinal: 9, Offset: 100, Segment: 3, Row: 2}
	c, err := encodeCursor(Chronological, id, filter, last, []uint64{3, 5})
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeCursor(c.Encode(), id, Chronological, filter)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if got.payload.Last != last {
		t.Fatalf("last mismatch: %+v", got.payload.Last)
	}
	if len(got.payload.Consumed) != 2 || got.payload.Consumed[0] != 3 {
		t.Fatalf("consumed mismatch: %v", got.payload.Consumed)
	}

	// Tampered text is rejected.
	token := c.Encode()
	if _, err := decodeCursor(token[:len(token)-2]+"AA", id, Chronological, filter); err == nil {
		t.Fatal("tampered token accepted")
	}
	// Different archive identity rejected.
	other := id
	other.Size = 2048
	if _, err := decodeCursor(token, other, Chronological, filter); err == nil {
		t.Fatal("different archive accepted")
	}
	// Different order rejected.
	if _, err := decodeCursor(token, id, Identity, filter); err == nil {
		t.Fatal("different order accepted")
	}
	// Different filter rejected.
	otherFilter := filter
	otherFilter.Window = model.Window{First: 1, Last: 2}
	if _, err := decodeCursor(token, id, Chronological, otherFilter); err == nil {
		t.Fatal("different filter accepted")
	}
}

func TestFilterFingerprintStableAndSensitive(t *testing.T) {
	base := archive.DefaultOptions().Filter
	a := filterFingerprint(base)
	b := filterFingerprint(base)
	if a != b {
		t.Fatal("fingerprint not stable")
	}
	// Map iteration order must not change the digest.
	withClocks := base
	withClocks.Clocks = map[uint32]struct{}{1: {}, 2: {}}
	first := filterFingerprint(withClocks)
	for i := 0; i < 10; i++ {
		if filterFingerprint(withClocks) != first {
			t.Fatal("fingerprint varies across calls (map ordering)")
		}
	}
	changed := withClocks
	changed.Clocks = map[uint32]struct{}{2: {}}
	if filterFingerprint(changed) == first {
		t.Fatal("different clock sets share a fingerprint")
	}
	ord := base
	ord.Ordinals = &model.OrdinalRange{First: 1, Last: 9}
	if filterFingerprint(ord) == a {
		t.Fatal("ordinal filter not distinguished")
	}
}

func TestEntryBefore(t *testing.T) {
	// Chronological: only strictly-earlier time is provably behind.
	c := cursorPosition{Time: 10, Clock: 1, Ordinal: 5}
	if !entryBefore(entryWithTime(8, 9), Chronological, c) {
		t.Fatal("earlier-time segment should be skipped")
	}
	if entryBefore(entryWithTime(10, 10), Chronological, c) {
		t.Fatal("same-time segment must not be metadata-skipped")
	}
	if entryBefore(entryWithTime(11, 12), Chronological, c) {
		t.Fatal("later-time segment must not be skipped")
	}
	// Identity: clock then ordinal.
	if !entryBefore(entryWithClockOrd(1, 4), Identity, c) {
		t.Fatal("earlier clock should be skipped")
	}
	if entryBefore(entryWithClockOrd(1, 6), Identity, c) {
		t.Fatal("same clock later ordinal must not be skipped")
	}
	// Physical: offset.
	phys := cursorPosition{Offset: 500}
	if !entryBefore(entryWithOffset(499), Physical, phys) {
		t.Fatal("earlier offset should be skipped")
	}
	if entryBefore(entryWithOffset(500), Physical, phys) {
		t.Fatal("same/later offset must not be skipped")
	}
}

func entryWithTime(first, last int64) index.Entry {
	return index.Entry{Time: model.Window{First: first, Last: last}}
}
func entryWithClockOrd(clock uint32, ordinal uint64) index.Entry {
	return index.Entry{Clock: clock, Ordinal: model.OrdinalRange{First: ordinal, Last: ordinal}}
}
func entryWithOffset(offset int64) index.Entry {
	return index.Entry{Offset: offset}
}
