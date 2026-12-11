package e05lineage

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quillspan/internal/archive"
	"quillspan/internal/framing"
	"quillspan/internal/lineage"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

const lineageCSV = `clock,1,bench-a,0,2
clock,2,bench-b,1,1
point,1,4,-1,0000000000000000
point,2,0,-3,7ff8000000000111
point,1,5,0,8000000000000000
point,2,1,-1,fff0000000000000
point,1,8,0,7ff0000000000000
point,2,2,3,7ff0000000000029
point,1,9,2,8000000000000001
point,2,3,4,3ff0000000000000
`

const wrongLineageCSV = `clock,1,bench-a,0,2
clock,2,bench-b,1,1
point,1,4,-1,1111111111111111
point,2,0,-3,7ff8000000000111
point,1,5,0,9000000000000000
point,2,1,-1,fff0000000000000
point,1,8,0,7ff0000000000000
point,2,2,3,7ff0000000000029
point,1,9,2,8000000000000001
point,2,3,4,3ff0000000000000
`

func writeCSVArchive(t *testing.T, dir, name, csv string, version byte, segment int) *archive.Archive {
	t.Helper()
	path := filepath.Join(dir, name)
	opts := archive.DefaultWriteOptions()
	opts.Version = version
	opts.SegmentSamples = segment
	if _, err := archive.ImportFile(strings.NewReader(csv), path, opts); err != nil {
		t.Fatalf("import %s: %v", name, err)
	}
	opened, err := archive.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestLineageRepackTraceAndRejection exercises the full E05 workflow:
// lineage-bearing repack of a time crop, sidecar + embedded document,
// bidirectional trace, out-of-crop detection and wrong-source rejection.
func TestLineageRepackTraceAndRejection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := writeCSVArchive(t, dir, "old.qsp", lineageCSV, framing.Legacy, 2)
	srcPath := filepath.Join(dir, "old.qsp")

	cropPath := filepath.Join(dir, "crop.qsp")
	mapPath := filepath.Join(dir, "map.json")
	selection := archive.DefaultOptions()
	selection.Filter.Window = model.Window{First: 0, Last: 4}
	writeOpts := archive.DefaultWriteOptions()
	writeOpts.Version = framing.Paged
	writeOpts.SegmentSamples = 2

	receipt, err := src.Repack(ctx, cropPath, archive.RepackOptions{
		Selection: selection, Write: writeOpts, LineagePath: mapPath,
	})
	if err != nil {
		t.Fatalf("lineage repack: %v", err)
	}
	if !receipt.Published || receipt.Lineage == nil || receipt.Lineage.Records != 5 {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}

	doc, err := lineage.LoadFile(mapPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Records) != 5 {
		t.Fatalf("expected 5 mapping records, got %d", len(doc.Records))
	}
	if doc.Kind != lineage.Kind || doc.Version != lineage.Version {
		t.Fatalf("bad document header: %+v", doc)
	}
	if want := sha256File(t, srcPath); doc.Source.SHA256 != want {
		t.Fatalf("source sha binding %q != file %q", doc.Source.SHA256, want)
	}
	if doc.Crop.First != 0 || doc.Crop.Last != 4 {
		t.Fatalf("crop descriptor wrong: %+v", doc.Crop)
	}

	// The lineage content fingerprints must equal the fingerprint command's
	// layout-independent digest of the whole source.
	fp, err := query.Digest(ctx, src, archive.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	digests := make(map[uint32]string, len(fp.Clocks))
	for _, clockDigest := range fp.Clocks {
		digests[clockDigest.Clock.ID] = clockDigest.SHA256
	}
	for _, printed := range doc.Source.Fingerprints {
		if digests[printed.Clock.ID] != printed.SHA256 {
			t.Fatalf("lineage fingerprint for clock %d disagrees with query.Digest", printed.Clock.ID)
		}
	}

	crop, err := archive.Open(cropPath)
	if err != nil {
		t.Fatal(err)
	}
	defer crop.Close()
	if crop.Lineage() == nil || len(crop.Lineage().Records) != 5 {
		t.Fatal("derived archive must carry the embedded lineage frame")
	}
	if crop.Info().Lineage == nil || crop.Info().Lineage.Records != 5 {
		t.Fatalf("info lineage summary missing: %+v", crop.Info().Lineage)
	}
	if crop.Lineage().Source.SHA256 != doc.Source.SHA256 {
		t.Fatal("embedded and sidecar source bindings differ")
	}

	// New coordinate -> old coordinate, with full correspondence checks.
	first := doc.Records[0]
	reply := query.TraceOne(ctx, crop, src, doc, query.TraceQuery{
		Direction: query.DirectionNewToOld, Offset: first.New.Offset, Row: int(first.New.Row),
	})
	if reply.Status != query.StatusMatched || reply.Checks == nil || !reply.Checks.All {
		t.Fatalf("new->old trace failed: status=%s reason=%s checks=%+v", reply.Status, reply.Reason, reply.Checks)
	}
	if reply.Old == nil || reply.Old.Source != first.Old {
		t.Fatalf("old side position not verified: %+v", reply.Old)
	}

	// Old identity of a cropped-out point -> explicit outside-crop answer.
	outside := query.TraceOne(ctx, crop, src, doc, query.TraceQuery{
		Direction: query.DirectionOldToNew, Key: &model.Key{Clock: 1, Ordinal: 4},
	})
	if outside.Status != query.StatusOutsideCrop || outside.OK != true {
		t.Fatalf("expected outside-crop, got status=%s ok=%v reason=%s", outside.Status, outside.OK, outside.Reason)
	}

	// Old coordinate of a retained point -> new coordinate.
	retained := doc.ByKey(model.Key{Clock: 1, Ordinal: 9})
	if retained == nil {
		t.Fatal("missing ordinal 9 record")
	}
	back := query.TraceOne(ctx, crop, src, doc, query.TraceQuery{
		Direction: query.DirectionOldToNew, Offset: retained.Old.Offset, Row: int(retained.Old.Row),
	})
	if back.Status != query.StatusMatched || !back.Checks.All {
		t.Fatalf("old->new trace failed: %s %s %+v", back.Status, back.Reason, back.Checks)
	}
	if back.New == nil || back.New.Source != retained.New {
		t.Fatalf("new side position mismatch: %+v want %+v", back.New, retained.New)
	}

	// A structurally identical but different source must be explicitly rejected.
	wrong := writeCSVArchive(t, dir, "wrong.qsp", wrongLineageCSV, framing.Legacy, 2)
	rejected := query.TraceOne(ctx, crop, wrong, doc, query.TraceQuery{
		Direction: query.DirectionNewToOld, Offset: first.New.Offset, Row: int(first.New.Row),
	})
	if rejected.Status != query.StatusSourceMismatch || rejected.OK {
		t.Fatalf("wrong source must be rejected, got status=%s ok=%v", rejected.Status, rejected.OK)
	}
	if rejected.Source == nil || rejected.Source.Accepted || rejected.Source.CatalogMatch != true ||
		rejected.Source.FileMatch || rejected.Source.ContentMatch {
		t.Fatalf("wrong-source check detail wrong: %+v", rejected.Source)
	}

	// Full report verifies every record against both physical streams.
	report := query.TraceAll(ctx, crop, src, doc)
	if report.Status != query.StatusAllVerified || report.Summary.Verified != 5 || report.Summary.Failed != 0 {
		t.Fatalf("TraceAll failed: %s %+v reason=%s", report.Status, report.Summary, report.Reason)
	}

	// A plain repack without lineage stays free of the trailer.
	plainPath := filepath.Join(dir, "plain.qsp")
	if _, err := src.Repack(ctx, plainPath, archive.RepackOptions{Write: writeOpts}); err != nil {
		t.Fatal(err)
	}
	plain, err := archive.Open(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if plain.Lineage() != nil {
		t.Fatal("lineage must be opt-in")
	}
}

// TestLineageFailurePreservesExistingArtifacts proves a failed lineage repack
// neither replaces a pre-existing archive nor its sidecar map.
func TestLineageFailurePreservesExistingArtifacts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	writeCSVArchive(t, dir, "old.qsp", lineageCSV, framing.Legacy, 2)
	srcPath := filepath.Join(dir, "old.qsp")

	existingCrop := filepath.Join(dir, "existing.qsp")
	existingMap := filepath.Join(dir, "existing.map.json")
	cropSentinel := []byte("PREVIOUS-NEW-ARCHIVE-CONTENT")
	mapSentinel := []byte(`{"kind":"quillspan-lineage","version":1,"sentinel":true}`)
	if err := os.WriteFile(existingCrop, cropSentinel, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingMap, mapSentinel, 0o644); err != nil {
		t.Fatal(err)
	}
	beforeCrop := sha256File(t, existingCrop)
	beforeMap := sha256File(t, existingMap)

	// Corrupt the time method of the first data frame and repair its CRCs so
	// the frame is structurally located but fails decoding.
	data, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	catalogBytes := binary.LittleEndian.Uint32(data[12:])
	first := int64(32 + catalogBytes)
	bodySize := binary.LittleEndian.Uint32(data[first+8:])
	bodyStart := first + framing.FrameBytes
	data[bodyStart+52] = 254
	body := data[bodyStart : bodyStart+int64(bodySize)]
	binary.LittleEndian.PutUint32(data[first+12:], framing.Checksum(body))
	binary.LittleEndian.PutUint32(data[first+28:], framing.Checksum(data[first:first+28]))
	damagedPath := filepath.Join(dir, "damaged.qsp")
	if err := os.WriteFile(damagedPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	damaged, err := archive.Open(damagedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer damaged.Close()

	opts := archive.DefaultWriteOptions()
	_, err = damaged.Repack(ctx, existingCrop, archive.RepackOptions{
		Write: opts, LineagePath: existingMap,
	})
	if !errors.Is(err, archive.ErrIncomplete) {
		t.Fatalf("expected ErrIncomplete, got %v", err)
	}
	if got := sha256File(t, existingCrop); got != beforeCrop {
		t.Fatal("existing archive was partially replaced")
	}
	if got := sha256File(t, existingMap); got != beforeMap {
		t.Fatal("existing lineage map was partially replaced")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".quillspan-") {
			t.Fatalf("staged temp file left behind: %s", entry.Name())
		}
	}
}
