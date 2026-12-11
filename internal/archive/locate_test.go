package archive_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"
	"testing"

	"quillspan/internal/archive"
	"quillspan/internal/bitindex"
	"quillspan/internal/framing"
	"quillspan/internal/model"
)

const (
	bitsPosZero uint64 = 0x0000000000000000
	bitsNegZero uint64 = 0x8000000000000000
	bitsNaNOne  uint64 = 0x7ff8000000000111
	bitsNaNTwo  uint64 = 0x7ff8000000000222
	bitsMarker  uint64 = 0x3ff0000000000000
)

// locateArchive builds a many-segment archive where the marker pattern occurs
// in exactly one segment, returning the raw bytes and the marker segment id.
func locateArchive(t *testing.T, version byte) ([]byte, uint64) {
	t.Helper()
	cat, err := model.NewCatalog([]model.Clock{{ID: 1, Name: "north", Origin: 0, Step: 1}})
	if err != nil {
		t.Fatal(err)
	}
	var content bytes.Buffer
	options := archive.DefaultWriteOptions()
	options.Version = version
	options.SegmentSamples = 4
	w, err := archive.NewWriter(&content, cat, options)
	if err != nil {
		t.Fatal(err)
	}
	var markerSegment uint64
	total := 40 * 4 // 40 segments, four samples each
	for i := 0; i < total; i++ {
		bits := bitsPosZero
		if i%2 == 1 {
			bits = bitsNegZero
		}
		// Plant the unique marker in the single segment number 17 (samples 64..67).
		if i == 65 {
			bits = bitsMarker
			markerSegment = uint64(i/4) + 1
		}
		p := model.Sample{Clock: 1, Ordinal: uint64(i), Tick: int64(i), Bits: bits}
		if err := w.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	return content.Bytes(), markerSegment
}

func writeSidecar(t *testing.T, path string, a *archive.Archive, ix *bitindex.Index) bitindex.Identity {
	t.Helper()
	identity, err := a.IndexIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := bitindex.Save(path, ix, identity); err != nil {
		t.Fatal(err)
	}
	return identity
}

func TestLocateSkipsExcludedSegments(t *testing.T) {
	for _, version := range []byte{framing.Legacy, framing.Paged} {
		data, markerSegment := locateArchive(t, version)
		dir := t.TempDir()
		path := dir + "/lot.qsp"
		if err := writeFile(path, data); err != nil {
			t.Fatal(err)
		}
		a, err := archive.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		ix, build, err := a.BuildBitIndex(context.Background(), 0, framing.DefaultScanBytes)
		if err != nil || !build.Complete {
			t.Fatalf("build err=%v report=%+v", err, build)
		}
		writeSidecar(t, path, a, ix)

		var got []model.Point
		report, err := a.Locate(context.Background(), []uint64{bitsMarker}, archive.DefaultOptions(),
			func(p model.Point) error { got = append(got, p); return nil })
		if err != nil {
			t.Fatal(err)
		}
		if !report.Complete || report.Strategy != "bitindex" {
			t.Fatalf("report=%+v", report)
		}
		if report.TotalSegments != 40 {
			t.Fatalf("total segments = %d, want 40", report.TotalSegments)
		}
		if report.CandidateSegments != 1 || report.VisitedSegments != 1 || report.IO.DataBodies != 1 {
			t.Fatalf("did not prune to one segment: %+v", report)
		}
		if len(got) != 1 || got[0].Bits != bitsMarker || got[0].Source.Segment != markerSegment {
			t.Fatalf("marker hits = %+v, want segment %d", got, markerSegment)
		}
		if got[0].Time != 65 || got[0].Ordinal != 65 || got[0].Source.Row != 1 {
			t.Fatalf("point identity/position wrong: %+v", got[0])
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLocatePhysicalFallbackReadsAll(t *testing.T) {
	data, _ := locateArchive(t, framing.Paged)
	a, err := archive.OpenReader(bytes.NewReader(data), int64(len(data))) // no path -> no sidecar
	if err != nil {
		t.Fatal(err)
	}
	var got []model.Point
	report, err := a.Locate(context.Background(), []uint64{bitsMarker}, archive.DefaultOptions(),
		func(p model.Point) error { got = append(got, p); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if report.Strategy != "physical" || report.VisitedSegments != 40 || report.IO.DataBodies != 40 {
		t.Fatalf("physical fallback did not read every segment: %+v", report)
	}
	if len(got) != 1 || got[0].Bits != bitsMarker {
		t.Fatalf("physical hits = %+v", got)
	}
}

func TestLocateDistinguishesSignedZeroAndNaNs(t *testing.T) {
	data, _ := locateArchive(t, framing.Paged)
	dir := t.TempDir()
	path := dir + "/lot.qsp"
	if err := writeFile(path, data); err != nil {
		t.Fatal(err)
	}
	a, err := archive.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ix, _, err := a.BuildBitIndex(context.Background(), 0, framing.DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	writeSidecar(t, path, a, ix)

	count := func(want ...uint64) (uint64, uint64) {
		report, err := a.Locate(context.Background(), want, archive.DefaultOptions(),
			func(model.Point) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return report.MatchedSamples, report.VisitedSegments
	}
	negZero, _ := count(bitsNegZero)
	posZero, _ := count(bitsPosZero)
	// 80 even-indexed +0 samples; 80 odd-indexed -0 samples minus index 65,
	// which was overwritten by the marker.
	if posZero != 80 || negZero != 79 || posZero+negZero != 159 {
		t.Fatalf("zero split wrong: +0=%d -0=%d", posZero, negZero)
	}
	// Two different NaN payloads never occur, so neither should read a body.
	n1, read1 := count(bitsNaNOne)
	n2, read2 := count(bitsNaNTwo)
	if n1 != 0 || n2 != 0 || read1 != 0 || read2 != 0 {
		t.Fatalf("absent NaN payloads triggered reads: %d/%d %d/%d", n1, read1, n2, read2)
	}
}

func TestLocateReportsUnreadableCandidate(t *testing.T) {
	data, markerSegment := locateArchive(t, framing.Paged)
	dir := t.TempDir()
	path := dir + "/lot.qsp"
	if err := writeFile(path, data); err != nil {
		t.Fatal(err)
	}
	a, err := archive.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ix, _, err := a.BuildBitIndex(context.Background(), 0, framing.DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	writeSidecar(t, path, a, ix)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	// Corrupt the marker segment's body so the single candidate cannot decode.
	damaged := bytes.Clone(data)
	first := locateDataStart(t, damaged)
	offset := markerOffset(t, damaged, first, markerSegment)
	body := damaged[offset+framing.FrameBytes:]
	size := binary.LittleEndian.Uint32(damaged[offset+8:])
	body = body[:size]
	body[52] = 254 // invalid value-lane method id
	binary.LittleEndian.PutUint32(damaged[offset+12:], framing.Checksum(body))
	binary.LittleEndian.PutUint32(damaged[offset+28:], framing.Checksum(damaged[offset:offset+28]))
	if err := writeFile(path, damaged); err != nil {
		t.Fatal(err)
	}

	b, err := archive.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	report, err := b.Locate(context.Background(), []uint64{bitsMarker}, archive.DefaultOptions(),
		func(model.Point) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if report.Complete {
		t.Fatal("expected incomplete report for an unreadable candidate")
	}
	if report.MatchedSamples != 0 || len(report.UnreadableCandidates) != 1 {
		t.Fatalf("unreadable candidate not reported: %+v", report)
	}
	u := report.UnreadableCandidates[0]
	if u.Segment != markerSegment || u.Offset != offset || u.End <= offset {
		t.Fatalf("unreadable location wrong: %+v offset=%d segment=%d", u, offset, markerSegment)
	}
	if !slices.ContainsFunc(report.Issues, func(i archive.Issue) bool { return i.Data }) {
		t.Fatal("expected a data-loss issue alongside the unreadable candidate")
	}
}

func writeFile(path string, data []byte) error {
	return writeWholeFile(path, data)
}
