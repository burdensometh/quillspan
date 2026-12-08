package archive_test

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"slices"
	"testing"

	"quillspan/internal/archive"
	"quillspan/internal/framing"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

// overflowFixture builds a two-clock archive where the tail of clock "wide"
// cannot project to signed int64 common nanoseconds. With three samples per
// segment the physical layout is: a mixed segment (one projectable row plus
// two untimed rows), the ordinary clock's clean segment, then an
// all-untimed singleton-ish segment holding ordinal 13.
func overflowFixture(t *testing.T, version byte) ([]byte, []model.Sample, uint64) {
	t.Helper()
	cat, err := model.NewCatalog([]model.Clock{
		{ID: 1, Name: "wide", Origin: math.MaxInt64 - 807, Step: 1000},
		{ID: 2, Name: "steady", Origin: 0, Step: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	samples := []model.Sample{
		{Clock: 1, Ordinal: 10, Tick: 0, Bits: 0x3ff0000000000000},
		{Clock: 1, Ordinal: 11, Tick: 1, Bits: 0x4000000000000000},
		{Clock: 1, Ordinal: 12, Tick: 2, Bits: 0x4008000000000000},
		{Clock: 2, Ordinal: 0, Tick: 0, Bits: 0x3ff0000000000000},
		{Clock: 2, Ordinal: 1, Tick: 1, Bits: 0x4000000000000000},
		{Clock: 2, Ordinal: 2, Tick: 2, Bits: 0x4008000000000000},
		{Clock: 1, Ordinal: 13, Tick: 3, Bits: 0x4010000000000000},
	}
	var content bytes.Buffer
	options := archive.DefaultWriteOptions()
	options.Version = version
	options.SegmentSamples = 3
	writer, err := archive.NewWriter(&content, cat, options)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range samples {
		if err := writer.Add(sample); err != nil {
			t.Fatalf("Add %s: %v", sample.Key(), err)
		}
	}
	receipt, err := writer.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Samples != uint64(len(samples)) || receipt.UntimedSamples != 3 || receipt.Segments != 3 {
		t.Fatalf("receipt = %+v", receipt)
	}
	return content.Bytes(), samples, receipt.UntimedSamples
}

func keyOf(p model.Point) model.Key { return p.Key() }

func TestOverflowArchiveRecoversAllPointsBothRevisions(t *testing.T) {
	for _, version := range []byte{1, 2} {
		data, gold, untimed := overflowFixture(t, version)
		a := opened(t, data)

		// A default full scan keeps every point, including the unprojectable
		// ones, and reconstructs the exact local identity and bits.
		points, report := scan(t, a, archive.DefaultOptions())
		if !report.Complete || report.PublishedSamples != uint64(len(gold)) {
			t.Fatalf("v%d full scan report=%+v", version, report)
		}
		gotSamples := make([]model.Sample, len(points))
		var untimedKeys []model.Key
		for i, p := range points {
			gotSamples[i] = p.Sample
			if !p.TimeValid {
				if p.Time != 0 {
					t.Fatalf("untimed point %s carries nonzero canonical time %d", p.Key(), p.Time)
				}
				untimedKeys = append(untimedKeys, p.Key())
			}
		}
		slices.SortFunc(gotSamples, func(a, b model.Sample) int { return model.CompareKey(a.Key(), b.Key()) })
		want := slices.Clone(gold)
		slices.SortFunc(want, func(a, b model.Sample) int { return model.CompareKey(a.Key(), b.Key()) })
		if !slices.Equal(gotSamples, want) {
			t.Fatalf("v%d recovered samples differ from input", version)
		}
		wantUntimed := []model.Key{{Clock: 1, Ordinal: 11}, {Clock: 1, Ordinal: 12}, {Clock: 1, Ordinal: 13}}
		slices.SortFunc(untimedKeys, model.CompareKey)
		if !slices.Equal(untimedKeys, wantUntimed) {
			t.Fatalf("v%d untimed keys = %v", version, untimedKeys)
		}
		_ = untimed

		// The audit independently walks physical frames and cross-checks the
		// directory; the extended flags must compare equal both ways.
		audit, err := a.Audit(context.Background(), 0, framing.DefaultScanBytes)
		if err != nil {
			t.Fatal(err)
		}
		if !audit.Healthy() || !audit.DirectoryValid || audit.Matches != 3 {
			t.Fatalf("v%d audit unhealthy: %+v", version, audit)
		}
		if audit.UntimedSamples != 3 || audit.UntimedSegments != 2 {
			t.Fatalf("v%d audit untimed counts = %d samples / %d segments", version, audit.UntimedSamples, audit.UntimedSegments)
		}
		var wideTrack *archive.TrackReport
		for i := range audit.TrackReports {
			if audit.TrackReports[i].Clock.ID == 1 {
				wideTrack = &audit.TrackReports[i]
			}
		}
		if wideTrack == nil || wideTrack.Untimed != 3 || wideTrack.Time == nil ||
			wideTrack.Time.First != math.MaxInt64-807 || wideTrack.Time.Last != math.MaxInt64-807 {
			t.Fatalf("v%d wide track report = %+v", version, wideTrack)
		}

		// Directory entry flags describe the same segment shapes the reader
		// reconstructs.
		seenFlags := map[uint64]uint32{}
		_, err = a.Visit(context.Background(), archive.DefaultOptions(), func(s archive.Segment) error {
			seenFlags[s.Entry.ID] = s.Entry.Flags
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if seenFlags[1] != 1 || seenFlags[2] != 0 || seenFlags[3] != 1|2 {
			t.Fatalf("v%d entry flags = %v", version, seenFlags)
		}
	}
}

func TestOverflowTimeWindowsKeepProjectableSiblings(t *testing.T) {
	for _, version := range []byte{1, 2} {
		data, _, _ := overflowFixture(t, version)
		a := opened(t, data)

		// The wide clock's only projectable instant is Origin (tick 0). A
		// common-time window covering the valid tail of the int64 range must
		// return exactly that row from the mixed segment, under both the
		// indexed directory path and the physical traversal.
		window := model.Window{First: math.MaxInt64 - 1807, Last: math.MaxInt64}
		strict := archive.DefaultOptions()
		strict.Filter = model.Filter{Window: window}
		indexed, report := scan(t, a, strict)
		if !report.Complete {
			t.Fatalf("v%d indexed window scan incomplete: %+v", version, report)
		}
		strictPhysical := strict
		strictPhysical.Physical = true
		physical, physicalReport := scan(t, a, strictPhysical)
		if !physicalReport.Complete {
			t.Fatalf("v%d physical window scan incomplete: %+v", version, physicalReport)
		}
		wantKeys := []model.Key{{Clock: 1, Ordinal: 10}}
		if got := keysOfPoints(indexed); !slices.Equal(got, wantKeys) {
			t.Fatalf("v%d indexed window keys = %v", version, got)
		}
		if got := keysOfPoints(physical); !slices.Equal(got, wantKeys) {
			t.Fatalf("v%d physical window keys = %v", version, got)
		}
		if !slices.Equal(indexed, physical) {
			t.Fatalf("v%d indexed and physical window points differ", version)
		}

		// The other clock is unaffected and queries normally by its own times.
		other := archive.DefaultOptions()
		other.Filter = model.Filter{
			Window: model.Window{First: 0, Last: 2},
			Clocks: map[uint32]struct{}{2: {}},
		}
		rows, _ := scan(t, a, other)
		if got := keysOfPoints(rows); !slices.Equal(got, []model.Key{
			{Clock: 2, Ordinal: 0}, {Clock: 2, Ordinal: 1}, {Clock: 2, Ordinal: 2},
		}) {
			t.Fatalf("v%d other-clock keys = %v", version, got)
		}

		// Ordinal-only recovery (no explicit time window) reaches the untimed
		// rows with their local tick and exact bits.
		ordinalOnly := archive.DefaultOptions()
		ordinalOnly.Filter.Ordinals = &model.OrdinalRange{First: 11, Last: 13}
		recovered, _ := scan(t, a, ordinalOnly)
		got := keysOfPoints(recovered)
		slices.SortFunc(got, model.CompareKey)
		if !slices.Equal(got, []model.Key{
			{Clock: 1, Ordinal: 11}, {Clock: 1, Ordinal: 12}, {Clock: 1, Ordinal: 13},
		}) {
			t.Fatalf("v%d ordinal recovery keys = %v", version, got)
		}
		byOrdinal := map[uint64]model.Point{}
		for _, p := range recovered {
			byOrdinal[p.Ordinal] = p
		}
		if byOrdinal[11].Tick != 1 || byOrdinal[11].Bits != 0x4000000000000000 || byOrdinal[11].TimeValid {
			t.Fatalf("v%d ordinal 11 recovered wrong: %+v", version, byOrdinal[11])
		}
		if byOrdinal[13].Tick != 3 || byOrdinal[13].Bits != 0x4010000000000000 {
			t.Fatalf("v%d ordinal 13 recovered wrong: %+v", version, byOrdinal[13])
		}

		// The JSON row marks the missing common time explicitly as null.
		row := query.NewRow(byOrdinal[11])
		encoded, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded["time"] != nil || decoded["time_valid"] != false {
			t.Fatalf("v%d untimed row JSON = %s", version, encoded)
		}
		timedRow := query.NewRow(indexed[0])
		timedEncoded, _ := json.Marshal(timedRow)
		var timedDecoded map[string]any
		_ = json.Unmarshal(timedEncoded, &timedDecoded)
		if timedDecoded["time"] != float64(math.MaxInt64-807) || timedDecoded["time_valid"] != true {
			t.Fatalf("v%d timed row JSON = %s", version, timedEncoded)
		}
	}
}

func TestOverflowQueryReadAndSort(t *testing.T) {
	data, _, _ := overflowFixture(t, 2)
	a := opened(t, data)
	selection := query.Selection{Order: query.Identity, Options: archive.DefaultOptions()}
	var rows []query.Row
	report, err := query.Read(context.Background(), a, selection, func(p model.Point) error {
		rows = append(rows, query.NewRow(p))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Matched != 7 || report.Output != 7 || !report.Scan.Complete {
		t.Fatalf("identity query report = %+v", report)
	}
	wantOrder := []model.Key{
		{Clock: 1, Ordinal: 10}, {Clock: 1, Ordinal: 11}, {Clock: 1, Ordinal: 12}, {Clock: 1, Ordinal: 13},
		{Clock: 2, Ordinal: 0}, {Clock: 2, Ordinal: 1}, {Clock: 2, Ordinal: 2},
	}
	got := make([]model.Key, len(rows))
	for i, r := range rows {
		got[i] = model.Key{Clock: r.Clock, Ordinal: r.Ordinal}
	}
	if !slices.Equal(got, wantOrder) {
		t.Fatalf("identity row order = %v", got)
	}

	timeSelection := query.Selection{Order: query.Chronological, Options: archive.DefaultOptions()}
	var timeRows []query.Row
	if _, err := query.Read(context.Background(), a, timeSelection, func(p model.Point) error {
		timeRows = append(timeRows, query.NewRow(p))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Timed rows ascending by common time, then the untimed identity tail.
	wantTime := []model.Key{
		{Clock: 2, Ordinal: 0}, {Clock: 2, Ordinal: 1}, {Clock: 2, Ordinal: 2}, {Clock: 1, Ordinal: 10},
		{Clock: 1, Ordinal: 11}, {Clock: 1, Ordinal: 12}, {Clock: 1, Ordinal: 13},
	}
	gotTime := make([]model.Key, len(timeRows))
	for i, r := range timeRows {
		gotTime[i] = model.Key{Clock: r.Clock, Ordinal: r.Ordinal}
	}
	if !slices.Equal(gotTime, wantTime) {
		t.Fatalf("time row order = %v", gotTime)
	}
	for _, r := range timeRows[4:] {
		if r.Time != nil || r.TimeValid {
			t.Fatalf("expected untimed tail row, got %+v", r)
		}
	}
}

func keysOfPoints(points []model.Point) []model.Key {
	out := make([]model.Key, len(points))
	for i, p := range points {
		out[i] = p.Key()
	}
	return out
}
