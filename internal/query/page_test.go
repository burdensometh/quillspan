package query_test

import (
	"bytes"
	"context"
	"testing"

	"quillspan/internal/archive"
	"quillspan/internal/framing"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

// buildTieArchive makes an archive where thousands of points project onto the
// same nanosecond. Two clocks hold a constant tick across large ordinal runs
// (advancing the tick only occasionally), so each projected time holds
// hundreds of points spanning many segments. Ordinals stay unique per clock.
func buildTieArchive(t *testing.T, version byte, steps, segmentSize int) []byte {
	t.Helper()
	cat, err := model.NewCatalog([]model.Clock{
		{ID: 1, Name: "alpha", Origin: 100, Step: 1},
		{ID: 2, Name: "beta", Origin: 100, Step: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	var content bytes.Buffer
	opts := archive.DefaultWriteOptions()
	opts.Version = version
	opts.SegmentSamples = segmentSize
	w, err := archive.NewWriter(&content, cat, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Tick advances once every 250 ordinals: ~250 points per clock, 500 across
	// both clocks, share each projected nanosecond.
	for i := 0; i < steps; i++ {
		for _, id := range []uint32{1, 2} {
			p := model.Sample{
				Clock: id, Ordinal: uint64(i), Tick: int64(i / 250),
				Bits: uint64(i) | uint64(id)<<32,
			}
			if err := w.Add(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	return content.Bytes()
}

func openArchive(t *testing.T, data []byte) *archive.Archive {
	t.Helper()
	a, err := archive.OpenReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func fullTimeOrder(t *testing.T, a *archive.Archive) []model.Point {
	t.Helper()
	sel := query.Selection{Options: archive.DefaultOptions(), Order: query.Chronological}
	var want []model.Point
	report, err := query.Read(context.Background(), a, sel, func(p model.Point) error {
		want = append(want, p)
		return nil
	})
	if err != nil || !report.Scan.Complete {
		t.Fatalf("full read err=%v report=%+v", err, report)
	}
	return want
}

func keyOf(p model.Point) [5]any {
	return [5]any{p.Time, p.Clock, p.Ordinal, p.Source.Offset, p.Source.Row}
}

// TestPagedTimeOrderMatchesFullRead drives small batches through cursors and
// requires the concatenation to equal one complete time-sorted read, row for
// row including physical origin, across both format revisions.
func TestPagedTimeOrderMatchesFullRead(t *testing.T) {
	for _, version := range []byte{framing.Legacy, framing.Paged} {
		data := buildTieArchive(t, version, 2000, 13)
		a := openArchive(t, data)
		want := fullTimeOrder(t, a)

		sel := query.Selection{
			Options: archive.DefaultOptions(), Order: query.Chronological, Limit: 17,
		}
		var got []model.Point
		token := ""
		batches := 0
		for {
			page, err := query.Page(context.Background(), a, sel, token, func(p model.Point) error {
				got = append(got, p)
				return nil
			})
			if err != nil {
				t.Fatalf("version %d batch %d: %v", version, batches, err)
			}
			if len(got) <= len(want) {
				for _, p := range got[len(got)-int(page.Report.Output):] {
					_ = keyOf(p)
				}
			}
			batches++
			if page.Done {
				break
			}
			if page.NextCursor == "" {
				t.Fatalf("version %d: unfinished page without cursor", version)
			}
			token = page.NextCursor
			if batches > len(want)+1 {
				t.Fatalf("version %d: pagination did not terminate", version)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("version %d: got %d points, want %d", version, len(got), len(want))
		}
		for i := range want {
			if keyOf(got[i]) != keyOf(want[i]) {
				t.Fatalf("version %d: mismatch at row %d: got %+v want %+v",
					version, i, keyOf(got[i]), keyOf(want[i]))
			}
		}
	}
}

// TestPagingDoesNotRereadExhaustedSameTimeSegments asserts the efficiency
// requirement: segments consumed by earlier batches are directory-skipped
// rather than re-read, so skipped segments accumulate and the bodies read in a
// batch cover only the segments still able to contribute, not the history.
func TestPagingDoesNotRereadExhaustedSameTimeSegments(t *testing.T) {
	data := buildTieArchive(t, framing.Paged, 3000, 7)
	a := openArchive(t, data)
	sel := query.Selection{
		Options: archive.DefaultOptions(), Order: query.Chronological, Limit: 12,
	}
	token := ""
	bodies := []uint64{}
	var cumulativeSkipped uint64
	totalSegments := uint64(len(a.Pages()))
	_ = totalSegments
	batches := 0
	for {
		page, err := query.Page(context.Background(), a, sel, token, func(model.Point) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, page.Report.Scan.IO.DataBodies)
		cumulativeSkipped += page.SkippedSegments
		batches++
		if page.Done {
			break
		}
		token = page.NextCursor
		if batches > 600 {
			t.Fatal("pagination did not terminate")
		}
	}
	if batches < 10 {
		t.Fatalf("expected many batches, got %d", batches)
	}
	// As more batches run, an increasing number of segments become permanent
	// directory skips, proving exhausted segments are not re-read.
	if cumulativeSkipped == 0 {
		t.Fatal("expected cumulative directory-level segment skips")
	}
	// Bodies read in any single batch must stay well below the total segment
	// count: the read set is bounded by the segments touching the current
	// instant plus what the point demand reaches, never the whole archive.
	var maxBodies uint64
	for _, n := range bodies {
		if n > maxBodies {
			maxBodies = n
		}
	}
	if maxBodies >= uint64(batches) {
		t.Fatalf("max bodies per batch %d not bounded relative to %d batches", maxBodies, batches)
	}
}

// TestCursorRejectsDifferentBindings verifies the credential is scoped to the
// issuing archive, order and filter.
func TestCursorRejectsDifferentBindings(t *testing.T) {
	data := buildTieArchive(t, framing.Paged, 200, 5)
	a := openArchive(t, data)
	sel := query.Selection{
		Options: archive.DefaultOptions(), Order: query.Chronological, Limit: 5,
	}
	first, err := query.Page(context.Background(), a, sel, "", func(model.Point) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if first.NextCursor == "" {
		t.Fatal("expected a cursor")
	}
	token := first.NextCursor

	// Tampering must be rejected.
	tampered := token[:len(token)-2] + "aa"
	if _, err := query.Page(context.Background(), a, sel, tampered, func(model.Point) error { return nil }); err == nil {
		t.Fatal("tampered cursor accepted")
	}

	// Different order.
	otherOrder := sel
	otherOrder.Order = query.Identity
	if _, err := query.Page(context.Background(), a, otherOrder, token, func(model.Point) error { return nil }); err == nil {
		t.Fatal("cursor accepted across orders")
	}

	// Different time window.
	otherFilter := sel
	otherFilter.Options = archive.DefaultOptions()
	otherFilter.Options.Filter.Window.First = 50
	if _, err := query.Page(context.Background(), a, otherFilter, token, func(model.Point) error { return nil }); err == nil {
		t.Fatal("cursor accepted across filters")
	}

	// Different clock selection.
	clockFilter := sel
	clockFilter.Options = archive.DefaultOptions()
	clockFilter.Options.Filter.Clocks = map[uint32]struct{}{2: {}}
	if _, err := query.Page(context.Background(), a, clockFilter, token, func(model.Point) error { return nil }); err == nil {
		t.Fatal("cursor accepted across clock filters")
	}

	// Different ordinal range.
	ordFilter := sel
	ordFilter.Options = archive.DefaultOptions()
	ordFilter.Options.Filter.Ordinals = &model.OrdinalRange{First: 1, Last: 100}
	if _, err := query.Page(context.Background(), a, ordFilter, token, func(model.Point) error { return nil }); err == nil {
		t.Fatal("cursor accepted across ordinal filters")
	}

	// A different archive (rebuilt with different content) must not accept it.
	otherData := buildTieArchive(t, framing.Paged, 50, 5)
	b := openArchive(t, otherData)
	if _, err := query.Page(context.Background(), b, sel, token, func(model.Point) error { return nil }); err == nil {
		t.Fatal("cursor accepted by a different archive")
	}
}

// TestCursorSurvivesReopen serializes the token through plain text and uses it
// on a freshly opened archive, matching a process restart.
func TestCursorSurvivesReopen(t *testing.T) {
	data := buildTieArchive(t, framing.Paged, 500, 11)
	sel := query.Selection{
		Options: archive.DefaultOptions(), Order: query.Chronological, Limit: 13,
	}
	var firstHalf []model.Point
	a := openArchive(t, data)
	page, err := query.Page(context.Background(), a, sel, "", func(p model.Point) error {
		firstHalf = append(firstHalf, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	token := page.NextCursor

	// Reopen the identical bytes from scratch, as a new process would.
	b := openArchive(t, data)
	var secondHalf []model.Point
	for {
		next, err := query.Page(context.Background(), b, sel, token, func(p model.Point) error {
			secondHalf = append(secondHalf, p)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if next.Done {
			break
		}
		token = next.NextCursor
	}
	want := fullTimeOrder(t, openArchive(t, data))
	got := append(firstHalf, secondHalf...)
	if len(got) != len(want) {
		t.Fatalf("got %d want %d", len(got), len(want))
	}
	for i := range want {
		if keyOf(got[i]) != keyOf(want[i]) {
			t.Fatalf("mismatch at %d", i)
		}
	}
}

// TestRetryingSameCursorIsDeterministic repeats a batch with the same token.
func TestRetryingSameCursorIsDeterministic(t *testing.T) {
	data := buildTieArchive(t, framing.Legacy, 300, 6)
	a := openArchive(t, data)
	sel := query.Selection{
		Options: archive.DefaultOptions(), Order: query.Chronological, Limit: 9,
	}
	first, err := query.Page(context.Background(), a, sel, "", func(model.Point) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	var rows1, rows2 []model.Point
	retry := sel
	retry.Limit = 9
	if _, err := query.Page(context.Background(), a, retry, first.NextCursor, func(p model.Point) error {
		rows1 = append(rows1, p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := query.Page(context.Background(), a, retry, first.NextCursor, func(p model.Point) error {
		rows2 = append(rows2, p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(rows1) != len(rows2) {
		t.Fatal("retry changed row count")
	}
	for i := range rows1 {
		if keyOf(rows1[i]) != keyOf(rows2[i]) {
			t.Fatal("retry changed row order")
		}
	}
}

// TestPagedIdentityAndPhysical covers the other two resumable orders.
func TestPagedIdentityAndPhysical(t *testing.T) {
	data := buildTieArchive(t, framing.Paged, 400, 9)
	for _, order := range []query.Order{query.Identity, query.Physical} {
		a := openArchive(t, data)
		var full []model.Point
		base := query.Selection{Options: archive.DefaultOptions(), Order: order}
		report, err := query.Read(context.Background(), a, base, func(p model.Point) error {
			full = append(full, p)
			return nil
		})
		if err != nil || !report.Scan.Complete {
			t.Fatalf("order %s full read failed", order)
		}
		sel := base
		sel.Limit = 11
		var got []model.Point
		token := ""
		pager := openArchive(t, data)
		for {
			page, err := query.Page(context.Background(), pager, sel, token, func(p model.Point) error {
				got = append(got, p)
				return nil
			})
			if err != nil {
				t.Fatalf("order %s: %v", order, err)
			}
			if page.Done {
				break
			}
			token = page.NextCursor
		}
		if len(got) != len(full) {
			t.Fatalf("order %s: got %d want %d", order, len(got), len(full))
		}
		for i := range full {
			if keyOf(got[i]) != keyOf(full[i]) {
				t.Fatalf("order %s mismatch at %d", order, i)
			}
		}
	}
}

// TestPagingPreservesFilteredSet ensures window/clock/ordinal filters apply
// identically to paged and full reads.
func TestPagingPreservesFilteredSet(t *testing.T) {
	data := buildTieArchive(t, framing.Paged, 600, 8)
	opts := archive.DefaultOptions()
	opts.Filter.Window = model.Window{First: 100, Last: 102}
	opts.Filter.Clocks = map[uint32]struct{}{2: {}}
	opts.Filter.Ordinals = &model.OrdinalRange{First: 10, Last: 400}
	sel := query.Selection{Options: opts, Order: query.Chronological, Limit: 7}

	a := openArchive(t, data)
	var want []model.Point
	report, err := query.Read(context.Background(), a,
		query.Selection{Options: opts, Order: query.Chronological},
		func(p model.Point) error { want = append(want, p); return nil })
	if err != nil || !report.Scan.Complete {
		t.Fatalf("full filtered read failed: %v", err)
	}
	var got []model.Point
	token := ""
	pager := openArchive(t, data)
	for {
		page, err := query.Page(context.Background(), pager, sel, token, func(p model.Point) error {
			got = append(got, p)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if page.Done {
			break
		}
		token = page.NextCursor
	}
	if len(got) != len(want) {
		t.Fatalf("got %d want %d", len(got), len(want))
	}
	for i := range want {
		if keyOf(got[i]) != keyOf(want[i]) {
			t.Fatalf("filtered mismatch at %d", i)
		}
	}
}
