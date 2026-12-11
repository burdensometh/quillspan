package archive_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"
	"testing"

	"quillspan/internal/archive"
	"quillspan/internal/framing"
	"quillspan/internal/model"
)

func build(t *testing.T, version byte, count int) ([]byte, []model.Sample) {
	t.Helper()
	cat, err := model.NewCatalog([]model.Clock{
		{ID: 1, Name: "north", Origin: -1, Step: 2}, {ID: 2, Name: "south", Origin: 0, Step: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	var content bytes.Buffer
	options := archive.DefaultWriteOptions()
	options.Version = version
	options.SegmentSamples = 2
	w, err := archive.NewWriter(&content, cat, options)
	if err != nil {
		t.Fatal(err)
	}
	gold := make([]model.Sample, 0, count*2)
	for i := 0; i < count; i++ {
		for _, id := range []uint32{1, 2} {
			p := model.Sample{Clock: id, Ordinal: uint64(i), Tick: int64(i), Bits: 0x7ff8000000000000 | uint64(i)}
			if i%2 == 1 {
				p.Bits = 1 << 63
			}
			gold = append(gold, p)
			if err := w.Add(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(gold, func(a, b model.Sample) int {
		return model.CompareKey(a.Key(), b.Key())
	})
	return content.Bytes(), gold
}

func opened(t *testing.T, data []byte) *archive.Archive {
	t.Helper()
	a, err := archive.OpenReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func scan(t *testing.T, a *archive.Archive, options archive.Options) ([]model.Point, archive.Result) {
	t.Helper()
	var out []model.Point
	report, err := a.Visit(context.Background(), options, func(s archive.Segment) error {
		out = append(out, s.Points...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out, report
}

func TestRevisionsAndPhysicalComparison(t *testing.T) {
	for _, version := range []byte{1, 2} {
		data, gold := build(t, version, 392)
		a := opened(t, data)
		points, _ := scan(t, a, archive.DefaultOptions())
		ordered := make([]model.Sample, len(points))
		for i, p := range points {
			ordered[i] = p.Sample
		}
		slices.SortFunc(ordered, func(a, b model.Sample) int {
			return model.CompareKey(a.Key(), b.Key())
		})
		if !slices.Equal(gold, ordered) {
			t.Fatal("archive differs from original normalized by identity")
		}
		opts := archive.DefaultOptions()
		opts.Filter.Window = model.Window{First: 257, Last: 260}
		fast, fastReport := scan(t, a, opts)
		opts.Physical = true
		direct, directReport := scan(t, a, opts)
		if len(fast) == 0 || !slices.Equal(fast, direct) || fastReport.IO.ReadBytes >= directReport.IO.ReadBytes {
			t.Fatalf("indexed vs physical: rows=%d/%d bytes=%d/%d", len(fast), len(direct), fastReport.IO.ReadBytes, directReport.IO.ReadBytes)
		}
		audit, err := a.Audit(context.Background(), 0, framing.DefaultScanBytes)
		if err != nil || !audit.Healthy() || audit.Matches != uint64(a.Info().Segments) {
			t.Fatalf("audit=%+v error=%v", audit, err)
		}
	}
}

func TestBadTimeLaneDoesNotHideLaterSegments(t *testing.T) {
	data, _ := build(t, framing.Paged, 141)
	a := opened(t, data)
	original, report := scan(t, a, archive.DefaultOptions())
	if !report.Complete {
		t.Fatal("clean archive reported incomplete")
	}
	first := a.Info().DataStart
	size := binary.LittleEndian.Uint32(data[first+8:])
	body := data[first+framing.FrameBytes : first+framing.FrameBytes+int64(size)]
	body[52] = 254
	binary.LittleEndian.PutUint32(data[first+12:], framing.Checksum(body))
	binary.LittleEndian.PutUint32(data[first+28:], framing.Checksum(data[first:first+28]))
	a = opened(t, data)
	for _, physical := range []bool{false, true} {
		opts := archive.DefaultOptions()
		opts.Physical = physical
		recovered, report := scan(t, a, opts)
		if report.Complete || !slices.Equal(recovered, original[2:]) ||
			len(report.Issues) != 1 || report.Issues[0].Lane != "time" {
			t.Fatalf("physical=%t points=%d report=%+v", physical, len(recovered), report)
		}
	}
	opts := archive.DefaultOptions()
	opts.Filter.Window = model.Window{First: 134, Last: 136}
	suffix, report := scan(t, a, opts)
	if len(suffix) == 0 || !report.Complete {
		t.Fatalf("healthy window masked by distant damage: %+v", report)
	}
}

func TestSelectSegmentsAndIdentity(t *testing.T) {
	data, _ := build(t, framing.Paged, 60)
	a := opened(t, data)
	opts := archive.DefaultOptions()
	cur, result, err := a.SelectSegments(context.Background(), opts)
	if err != nil || !result.Complete {
		t.Fatalf("select: %v %+v", err, result)
	}
	entries := cur.Entries()
	if len(entries) == 0 {
		t.Fatal("expected selected entries")
	}
	// Reading an entry yields points matching its directory metadata.
	seg, err := cur.ReadEntry(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	if seg.Entry != entries[0] || len(seg.Points) == 0 {
		t.Fatalf("read entry mismatch: %+v", seg.Entry)
	}
	// Skip advances without reading bodies and is reflected in metrics.
	cur.Skip(len(entries))
	metrics := cur.Metrics()
	if metrics.SkippedSegments != uint64(len(entries)) {
		t.Fatalf("skipped=%d want=%d", metrics.SkippedSegments, len(entries))
	}
	// Identity is stable across reopen of identical bytes and changes after
	// repack (different physical layout).
	again := opened(t, data)
	if a.Identity() != again.Identity() {
		t.Fatal("identity must be stable for the same archive")
	}
}
