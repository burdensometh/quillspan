package query_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"reflect"
	"testing"

	"quillspan/internal/archive"
	"quillspan/internal/framing"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

// qsCadenceFixture builds two clocks with a small segment size and the same
// round-robin arrival pattern as the process-level damage scenario:
//
//   - clock 1 "damaged" is dense ordinal/tick 0..47 in blocks of four;
//     physical segment 11 holds its ordinals 20..23 and is corrupted.
//   - clock 2 "healthy" is dense 0..23 and then jumps to ordinal 100 /
//     tick 500 at a segment boundary, producing a genuine 477 ns interval
//     (origin 5000). Its cross-segment pair (segment 12 -> 14) physically
//     brackets the corrupted clock-1 frame.
func qsCadenceFixture(t *testing.T, version byte) []byte {
	t.Helper()
	catalog, err := model.NewCatalog([]model.Clock{
		{ID: 1, Name: "damaged", Origin: 0, Step: 1},
		{ID: 2, Name: "healthy", Origin: 5000, Step: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	var content bytes.Buffer
	options := archive.DefaultWriteOptions()
	options.Version = version
	options.SegmentSamples = 4
	writer, err := archive.NewWriter(&content, catalog, options)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 48; i++ {
		if err := writer.Add(model.Sample{Clock: 1, Ordinal: uint64(i), Tick: int64(i), Bits: 0x4000000000000000 | uint64(i)}); err != nil {
			t.Fatal(err)
		}
		if i < 24 {
			if err := writer.Add(model.Sample{Clock: 2, Ordinal: uint64(i), Tick: int64(i), Bits: 0x4000000000000000 | uint64(i)}); err != nil {
				t.Fatal(err)
			}
		} else {
			k := i - 24
			if err := writer.Add(model.Sample{Clock: 2, Ordinal: uint64(100 + k), Tick: int64(500 + k), Bits: 0x4000000000000000 | uint64(100+k)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := writer.Finish(); err != nil {
		t.Fatal(err)
	}
	return content.Bytes()
}

type qsTestFrame struct {
	offset int64
	end    int64
	seq    uint64
	clock  uint32
}

func qsWalkDataFrames(t *testing.T, data []byte) []qsTestFrame {
	t.Helper()
	if len(data) < 32+48 || string(data[:8]) != "QUILLSPN" {
		t.Fatal("not a quillspan archive")
	}
	catalogBytes := binary.LittleEndian.Uint32(data[12:16])
	dataStart := int64(32 + catalogBytes)
	footer := data[len(data)-framing.FooterBytes:]
	dataEnd := int64(binary.LittleEndian.Uint64(footer[24:]))
	var frames []qsTestFrame
	for at := dataStart; at < dataEnd; {
		if string(data[at:at+4]) != "QSPF" {
			t.Fatalf("missing frame magic at %d", at)
		}
		payload := int64(binary.LittleEndian.Uint32(data[at+8:]))
		seq := binary.LittleEndian.Uint64(data[at+16:])
		frameEnd := at + framing.FrameBytes + payload
		clock := uint32(0)
		if at+framing.FrameBytes+4 <= frameEnd {
			clock = binary.LittleEndian.Uint32(data[at+framing.FrameBytes:])
		}
		frames = append(frames, qsTestFrame{offset: at, end: frameEnd, seq: seq, clock: clock})
		at = frameEnd
	}
	return frames
}

// qsCorruptCadenceFrame returns a corrupted copy and the targeted frame.
// mode "decode" rewrites a lane method and repairs both CRCs so the frame is
// structurally checksum-valid but fails decoding; mode "crc" flips a body
// byte and leaves the body checksum stale.
func qsCorruptCadenceFrame(t *testing.T, data []byte, seq uint64, mode string) ([]byte, qsTestFrame) {
	t.Helper()
	frames := qsWalkDataFrames(t, data)
	var target *qsTestFrame
	for i := range frames {
		if frames[i].seq == seq {
			target = &frames[i]
			break
		}
	}
	if target == nil {
		t.Fatalf("segment %d not found; frames=%+v", seq, frames)
	}
	if target.clock != 1 {
		t.Fatalf("segment %d belongs to clock %d, want 1", seq, target.clock)
	}
	corrupt := append([]byte(nil), data...)
	bodyAt := target.offset + framing.FrameBytes
	switch mode {
	case "decode":
		corrupt[bodyAt+52] = 254 // time lane method: unknown encoding
		body := corrupt[bodyAt:target.end]
		binary.LittleEndian.PutUint32(corrupt[target.offset+12:], framing.Checksum(body))
		envelope := corrupt[target.offset : target.offset+28]
		binary.LittleEndian.PutUint32(corrupt[target.offset+28:], framing.Checksum(envelope))
	case "crc":
		corrupt[bodyAt] ^= 0xff
	default:
		t.Fatalf("unknown corruption mode %q", mode)
	}
	return corrupt, *target
}

func qsRunCadence(t *testing.T, data []byte, physical bool, top int, clockFilter string) query.CadenceReport {
	t.Helper()
	opened, err := archive.OpenReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	options := archive.DefaultOptions()
	options.Physical = physical
	if clockFilter != "" {
		ids, err := model.ParseClocks(opened.Catalog(), []string{clockFilter})
		if err != nil {
			t.Fatal(err)
		}
		options.Filter.Clocks = ids
	}
	report, err := query.Cadence(context.Background(), opened, query.CadenceOptions{
		Selection: options, Top: top,
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func qsTrackByClock(t *testing.T, report query.CadenceReport, id uint32) query.CadenceTrack {
	t.Helper()
	for _, track := range report.Tracks {
		if track.Clock.ID == id {
			return track
		}
	}
	t.Fatalf("clock %d missing from tracks", id)
	return query.CadenceTrack{}
}

func TestQSCadenceDamageBridgeMarking(t *testing.T) {
	for _, version := range []byte{1, 2} {
		for _, physical := range []bool{false, true} {
			for _, mode := range []string{"decode", "crc"} {
				name := map[byte]string{1: "v1", 2: "v2"}[version]
				t.Run(name+"/"+map[bool]string{false: "indexed", true: "physical"}[physical]+"/"+mode, func(t *testing.T) {
					clean := qsCadenceFixture(t, version)
					damagedData, frame := qsCorruptCadenceFrame(t, clean, 11, mode)

					cleanReport := qsRunCadence(t, clean, physical, 20, "")
					damaged := qsRunCadence(t, damagedData, physical, 20, "")

					if damaged.Scan.Complete {
						t.Fatal("damaged scan reported complete")
					}
					if len(damaged.Scan.Losses) != 1 {
						t.Fatalf("want one structured loss, got %+v", damaged.Scan.Losses)
					}
					loss := damaged.Scan.Losses[0]
					if loss.Clock != 1 || loss.Offset != frame.offset || loss.End != frame.end || loss.Segment != frame.seq {
						t.Fatalf("loss range %+v does not locate frame %+v", loss, frame)
					}

					affected := damaged.Affected
					if len(affected) != 1 || affected[0].Clock.ID != 1 {
						t.Fatalf("want exactly clock 1 affected, got %+v", affected)
					}
					if affected[0].UncertainGaps != 1 || len(affected[0].Ranges) != 1 {
						t.Fatalf("affected summary wrong: %+v", affected[0])
					}

					bad1 := qsTrackByClock(t, damaged, 1)
					clean1 := qsTrackByClock(t, cleanReport, 1)
					if bad1.Samples != clean1.Samples-4 {
						t.Fatalf("damaged clock samples=%d want %d", bad1.Samples, clean1.Samples-4)
					}
					if len(bad1.UncertainGaps) != 1 {
						t.Fatalf("want one uncertain gap, got %+v", bad1.UncertainGaps)
					}
					ug := bad1.UncertainGaps[0]
					if !ug.Uncertain {
						t.Fatal("uncertain gap not flagged")
					}
					if ug.Before.Ordinal != 19 || ug.After.Ordinal != 24 {
						t.Fatalf("bridge endpoints ordinals %d -> %d, want 19 -> 24", ug.Before.Ordinal, ug.After.Ordinal)
					}
					if ug.Nanoseconds != 5 || ug.SkippedOrdinals != 4 {
						t.Fatalf("bridge distance=%d skipped=%d want 5/4", ug.Nanoseconds, ug.SkippedOrdinals)
					}
					if len(ug.Ranges) != 1 || ug.Ranges[0].Offset != frame.offset || ug.Ranges[0].End != frame.end {
						t.Fatalf("uncertain gap ranges %+v do not match frame", ug.Ranges)
					}
					if len(bad1.DamageRanges) != 1 || bad1.DamageRanges[0].Offset != frame.offset {
						t.Fatalf("track damage ranges %+v", bad1.DamageRanges)
					}
					// The bridge keeps its place in the long-gap ranking and is
					// flagged there too.
					if len(bad1.TopGaps) == 0 || bad1.TopGaps[0].After.Ordinal != 24 || !bad1.TopGaps[0].Uncertain {
						t.Fatalf("bridge should lead top_gaps flagged: %+v", bad1.TopGaps)
					}

					// The unaffected clock must be exactly the same report as
					// on the clean archive, including its genuine long
					// cross-segment gap that physically spans the damage.
					bad2 := qsTrackByClock(t, damaged, 2)
					clean2 := qsTrackByClock(t, cleanReport, 2)
					if !reflect.DeepEqual(bad2, clean2) {
						t.Fatalf("unaffected clock changed:\nclean=%+v\nbad=%+v", clean2, bad2)
					}
					if len(bad2.UncertainGaps) != 0 || len(bad2.DamageRanges) != 0 {
						t.Fatalf("healthy clock marked affected: %+v / %+v", bad2.UncertainGaps, bad2.DamageRanges)
					}
					top := bad2.TopGaps[0]
					if top.Before.Ordinal != 23 || top.After.Ordinal != 100 || top.Nanoseconds != 477 || top.Uncertain {
						t.Fatalf("genuine healthy cross-segment gap mishandled: %+v", top)
					}

					// The clean archive carries no uncertainty section at all.
					if len(cleanReport.Affected) != 0 {
						t.Fatalf("clean archive reported affected clocks: %+v", cleanReport.Affected)
					}
					for _, track := range cleanReport.Tracks {
						if len(track.UncertainGaps) != 0 || len(track.DamageRanges) != 0 {
							t.Fatalf("clean track %d has uncertainty data", track.Clock.ID)
						}
						for _, gap := range track.TopGaps {
							if gap.Uncertain || len(gap.Ranges) != 0 {
								t.Fatalf("clean gap marked uncertain: %+v", gap)
							}
						}
					}
				})
			}
		}
	}
}

func TestQSCadenceUncertainListTopAndFilter(t *testing.T) {
	data := qsCadenceFixture(t, 2)
	damaged, frame := qsCorruptCadenceFrame(t, data, 11, "decode")

	// -top 1 still ranks the bridge first; the dedicated uncertain list is
	// independent of the display limit.
	report := qsRunCadence(t, damaged, false, 1, "")
	bad1 := qsTrackByClock(t, report, 1)
	if len(bad1.TopGaps) != 1 || !bad1.TopGaps[0].Uncertain {
		t.Fatalf("top=1 ranking wrong: %+v", bad1.TopGaps)
	}
	if len(bad1.UncertainGaps) != 1 || bad1.UncertainGaps[0].Ranges[0].Offset != frame.offset {
		t.Fatalf("uncertain list missing bridge under top=1: %+v", bad1.UncertainGaps)
	}

	// Selecting only the unaffected clock yields the pristine track and no
	// affected summary, even though the archive contains damage elsewhere.
	healthyOnly := qsRunCadence(t, damaged, false, 20, "healthy")
	if len(healthyOnly.Tracks) != 1 || healthyOnly.Tracks[0].Clock.ID != 2 {
		t.Fatalf("clock filter returned %+v", healthyOnly.Tracks)
	}
	if len(healthyOnly.Affected) != 0 || len(healthyOnly.Tracks[0].UncertainGaps) != 0 {
		t.Fatalf("filtered healthy clock saw damage: %+v %+v", healthyOnly.Affected, healthyOnly.Tracks[0].UncertainGaps)
	}
	cleanHealthyOnly := qsRunCadence(t, data, false, 20, "healthy")
	if !reflect.DeepEqual(healthyOnly.Tracks[0], cleanHealthyOnly.Tracks[0]) {
		t.Fatal("filtered unaffected clock differs from clean filtered run")
	}
}
