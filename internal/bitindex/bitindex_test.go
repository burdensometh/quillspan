package bitindex

import (
	"slices"
	"testing"

	"quillspan/internal/model"
)

func pt(clock uint32, ordinal uint64, bits uint64) model.Point {
	return model.Point{Sample: model.Sample{Clock: clock, Ordinal: ordinal, Tick: int64(ordinal), Bits: bits}}
}

const (
	bitsPosZero uint64 = 0x0000000000000000
	bitsMarker  uint64 = 0x3ff0000000000000
)

func TestBuilderDistinguishesExactPatterns(t *testing.T) {
	b := NewBuilder()
	// Signed zeros and two NaN payloads are distinct even though they compare
	// equal as floats.
	points := []model.Point{
		pt(1, 0, 0x0000000000000000), // +0
		pt(1, 1, 0x8000000000000000), // -0
		pt(1, 2, 0x7ff8000000000111), // quiet NaN payload A
		pt(1, 3, 0x7ff8000000000222), // quiet NaN payload B
	}
	if err := b.Add(1, 90, 120, 1, points); err != nil {
		t.Fatal(err)
	}
	ix, _ := b.Build()
	if got := len(ix.dictionary); got != 4 {
		t.Fatalf("distinct patterns = %d, want 4", got)
	}
	candidates, ok := ix.Lookup(map[uint64]struct{}{0x8000000000000000: {}})
	if !ok || !slices.Equal(candidates, []uint64{1}) {
		t.Fatalf("negative zero lookup = %v, ok=%v", candidates, ok)
	}
	// A pattern never stored is absent and yields no candidates.
	candidates, ok = ix.Lookup(map[uint64]struct{}{0x0000000000000001: {}})
	if ok || len(candidates) != 0 {
		t.Fatalf("unseen pattern lookup = %v, ok=%v", candidates, ok)
	}
}

func TestOverflowSegmentStaysCandidate(t *testing.T) {
	b := NewBuilder()
	points := make([]model.Point, maxRecorded+1)
	for i := range points {
		points[i] = pt(1, uint64(i), uint64(i+1)) // all distinct
	}
	if err := b.Add(1, 90, 4000, 1, points); err != nil {
		t.Fatal(err)
	}
	ix, _ := b.Build()
	rec, found := ix.Record(1)
	if !found || !rec.Overflow {
		t.Fatalf("record = %+v found=%v, want overflow", rec, found)
	}
	// Any lookup, even for a pattern not otherwise known, must visit it.
	candidates, _ := ix.Lookup(map[uint64]struct{}{0xdeadbeef: {}})
	if !slices.Equal(candidates, []uint64{1}) {
		t.Fatalf("overflow candidates = %v, want [1]", candidates)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	b := NewBuilder()
	if err := b.Add(1, 90, 120, 1, []model.Point{
		pt(1, 0, 0x0000000000000000), pt(1, 1, 0x8000000000000000),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Add(2, 210, 120, 2, []model.Point{
		pt(2, 0, 0x8000000000000000), pt(2, 1, 0x3ff0000000000000),
	}); err != nil {
		t.Fatal(err)
	}
	ix, _ := b.Build()
	identity := Identity{ArchiveSize: 1004, DataEnd: 508, Segments: 2}
	data, err := ix.Encode(identity)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(data, identity)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ix.Lookup(map[uint64]struct{}{0x8000000000000000: {}})
	got, _ := decoded.Lookup(map[uint64]struct{}{0x8000000000000000: {}})
	if !slices.Equal(got, want) || !slices.Equal(got, []uint64{1, 2}) {
		t.Fatalf("decoded candidates = %v, want %v", got, want)
	}
	onlySecond, _ := decoded.Lookup(map[uint64]struct{}{0x3ff0000000000000: {}})
	if !slices.Equal(onlySecond, []uint64{2}) {
		t.Fatalf("exclusive-pattern candidates = %v, want [2]", onlySecond)
	}
}

func TestDecodeRejectsMismatchAndCorruption(t *testing.T) {
	b := NewBuilder()
	if err := b.Add(1, 90, 120, 1, []model.Point{pt(1, 0, 1)}); err != nil {
		t.Fatal(err)
	}
	ix, _ := b.Build()
	identity := Identity{ArchiveSize: 1004, DataEnd: 508, Segments: 1}
	data, err := ix.Encode(identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(data, Identity{ArchiveSize: 999, DataEnd: 508, Segments: 1}); err == nil {
		t.Fatal("expected rejection of a different archive identity")
	}
	corrupt := slices.Clone(data)
	corrupt[len(corrupt)-1] ^= 0xff // flip a body byte
	if _, err := Decode(corrupt, identity); err == nil {
		t.Fatal("expected body checksum to reject corruption")
	}
	headerCorrupt := slices.Clone(data)
	headerCorrupt[8] ^= 0xff
	if _, err := Decode(headerCorrupt, identity); err == nil {
		t.Fatal("expected header checksum to reject corruption")
	}
	truncated := slices.Clone(data[:headerBytes])
	if _, err := Decode(truncated, identity); err == nil {
		t.Fatal("expected truncated sidecar rejection")
	}
}

func TestEncodeRejectsOutOfSequenceAndDataEndOverflow(t *testing.T) {
	b := NewBuilder()
	if err := b.Add(1, 90, 120, 1, []model.Point{pt(1, 0, 1)}); err != nil {
		t.Fatal(err)
	}
	// A non-ascending segment id is rejected.
	if err := b.Add(1, 90, 120, 1, []model.Point{pt(1, 1, 2)}); err == nil {
		t.Fatal("expected non-ascending segment rejection")
	}
	ix, _ := b.Build()
	if _, err := ix.Encode(Identity{ArchiveSize: 1, DataEnd: 1 << 40, Segments: 1}); err == nil {
		t.Fatal("expected data-end overflow rejection")
	}
}

func TestBuildRejectsNonContiguousIDs(t *testing.T) {
	b := NewBuilder()
	if err := b.Add(1, 90, 120, 1, []model.Point{pt(1, 0, 1)}); err != nil {
		t.Fatal(err)
	}
	if err := b.Add(3, 330, 120, 1, []model.Point{pt(1, 2, 2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Build(); err == nil {
		t.Fatal("expected non-contiguous segment id rejection")
	}
}

func TestMissingSegmentIsMandatoryCandidateAndRoundTrips(t *testing.T) {
	b := NewBuilder()
	if err := b.Add(1, 90, 120, 1, []model.Point{pt(1, 0, bitsPosZero)}); err != nil {
		t.Fatal(err)
	}
	if err := b.MarkMissing(2, 210, 120); err != nil {
		t.Fatal(err)
	}
	if err := b.Add(3, 330, 120, 1, []model.Point{pt(1, 2, bitsMarker)}); err != nil {
		t.Fatal(err)
	}
	ix, _ := b.Build()
	if got := ix.Missing(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("missing ids = %v, want [2]", got)
	}
	// Even a pattern present nowhere forces the missing segment as candidate.
	candidates, _ := ix.Lookup(map[uint64]struct{}{0xabcdef: {}})
	if !slices.Equal(candidates, []uint64{2}) {
		t.Fatalf("missing-only candidates = %v, want [2]", candidates)
	}
	// A known pattern returns its segment plus the missing one.
	candidates, _ = ix.Lookup(map[uint64]struct{}{bitsMarker: {}})
	if !slices.Equal(candidates, []uint64{2, 3}) {
		t.Fatalf("candidates = %v, want [2 3]", candidates)
	}
	identity := Identity{ArchiveSize: 1004, DataEnd: 508, Segments: 3}
	data, err := ix.Encode(identity)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(data, identity)
	if err != nil {
		t.Fatal(err)
	}
	if got := decoded.Missing(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("decoded missing ids = %v, want [2]", got)
	}
	candidates, _ = decoded.Lookup(map[uint64]struct{}{0xabcdef: {}})
	if !slices.Equal(candidates, []uint64{2}) {
		t.Fatalf("decoded missing candidates = %v, want [2]", candidates)
	}
	if st := decoded.Stats(0); st.MissingSegments != 1 || st.IndexedSegments != 2 || st.Segments != 3 {
		t.Fatalf("stats = %+v", st)
	}
}
