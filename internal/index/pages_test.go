package index

import (
	"encoding/binary"
	"testing"

	"quillspan/internal/framing"
	"quillspan/internal/model"
)

// TestDecodeLegacyClockBoundWidth proves root directories written by the
// original format (36-byte clock bounds with no flags word) still decode.
func TestDecodeLegacyClockBoundWidth(t *testing.T) {
	cat, err := model.NewCatalog([]model.Clock{{ID: 1, Name: "c", Origin: 0, Step: 1}})
	if err != nil {
		t.Fatal(err)
	}
	const start int64 = 56 // 32-byte header + 24-byte one-clock catalog
	const dataEnd int64 = 200
	const leafBytes = framing.FrameBytes + listHeader + 1*EntryBytes // 104
	leafOffset := dataEnd
	rootOffset := dataEnd + leafBytes

	root := make([]byte, listHeader+pageFixed+boundsBytes)
	le.PutUint32(root, 1)
	le.PutUint16(root[4:], pageFixed)
	le.PutUint16(root[6:], boundsBytes) // legacy width
	p := root[listHeader:]
	le.PutUint64(p[0:], uint64(leafOffset)) // page envelope offset == leaf address
	le.PutUint32(p[8:], leafBytes)
	le.PutUint16(p[12:], 1) // entry count
	le.PutUint16(p[14:], 1) // clock bound count
	le.PutUint64(p[16:], uint64(start))
	le.PutUint64(p[24:], uint64(dataEnd))
	le.PutUint64(p[32:], 1) // first segment id
	b := p[pageFixed:]
	le.PutUint32(b[0:], 1)
	le.PutUint64(b[4:], 0) // time first
	le.PutUint64(b[12:], 0)
	le.PutUint64(b[20:], 0) // ordinal first
	le.PutUint64(b[28:], 0)

	footer := framing.Footer{Version: framing.Paged, Root: rootOffset, DataEnd: dataEnd, Segments: 1}
	pages, err := decodePages(root, start, footer, cat)
	if err != nil {
		t.Fatalf("legacy root decode: %v", err)
	}
	if len(pages) != 1 || len(pages[0].Clocks) != 1 {
		t.Fatalf("pages = %+v", pages)
	}
	cb := pages[0].Clocks[0]
	if cb.Flags != 0 || cb.Clock != 1 || cb.Time != (model.Window{}) || cb.Ordinal != (model.OrdinalRange{}) {
		t.Fatalf("legacy clock bound = %+v", cb)
	}
}

// TestEncodeDecodeExtendedClockBounds covers the flagged 40-byte records used
// by new archives, including an all-untimed page clock span.
func TestEncodeDecodeExtendedClockBounds(t *testing.T) {
	cat, err := model.NewCatalog([]model.Clock{{ID: 1, Name: "c", Origin: 0, Step: 1}})
	if err != nil {
		t.Fatal(err)
	}
	const start int64 = 56
	const dataEnd int64 = 200
	const leafBytes = framing.FrameBytes + listHeader + 1*EntryBytes
	rootOffset := dataEnd + leafBytes
	page := Page{
		Offset: dataEnd, Bytes: leafBytes, Count: 1,
		DataStart: start, DataEnd: dataEnd, FirstID: 1,
		Clocks: []ClockBounds{{
			Clock:   1,
			Flags:   EntryFlagHasUntimed | EntryFlagAllUntimed,
			Time:    model.Window{},
			Ordinal: model.OrdinalRange{First: 7, Last: 7},
		}},
	}
	root := encodePages([]Page{page})
	if got := binary.LittleEndian.Uint16(root[6:]); got != boundsBytesFlag {
		t.Fatalf("encoded bound width = %d, want %d", got, boundsBytesFlag)
	}
	footer := framing.Footer{Version: framing.Paged, Root: rootOffset, DataEnd: dataEnd, Segments: 1}
	pages, err := decodePages(root, start, footer, cat)
	if err != nil {
		t.Fatalf("extended root decode: %v", err)
	}
	got := pages[0].Clocks[0]
	if got.Flags != EntryFlagHasUntimed|EntryFlagAllUntimed || !got.AllUntimed() ||
		got.Ordinal.First != 7 || got.Ordinal.Last != 7 {
		t.Fatalf("extended clock bound = %+v", got)
	}
}

// TestSummarizeFlagsAndProjectedSpan checks aggregation across mixed, clean
// and all-untimed entries for one clock.
func TestSummarizeFlagsAndProjectedSpan(t *testing.T) {
	entries := []Entry{
		{Clock: 1, ID: 1, Flags: EntryFlagHasUntimed, Time: model.Window{First: 10, Last: 10}, Ordinal: model.OrdinalRange{First: 10, Last: 12}},
		{Clock: 1, ID: 2, Flags: 0, Time: model.Window{First: 20, Last: 22}, Ordinal: model.OrdinalRange{First: 13, Last: 14}},
		{Clock: 1, ID: 3, Flags: EntryFlagHasUntimed | EntryFlagAllUntimed, Time: model.Window{}, Ordinal: model.OrdinalRange{First: 15, Last: 15}},
		{Clock: 2, ID: 4, Flags: EntryFlagHasUntimed | EntryFlagAllUntimed, Time: model.Window{}, Ordinal: model.OrdinalRange{First: 1, Last: 2}},
	}
	bounds := summarize(entries)
	if len(bounds) != 2 {
		t.Fatalf("bounds = %+v", bounds)
	}
	c1 := bounds[0]
	if c1.Clock != 1 || c1.Flags != EntryFlagHasUntimed || c1.AllUntimed() {
		t.Fatalf("clock 1 aggregate = %+v", c1)
	}
	if c1.Time != (model.Window{First: 10, Last: 22}) || c1.Ordinal != (model.OrdinalRange{First: 10, Last: 15}) {
		t.Fatalf("clock 1 spans = time %+v ordinal %+v", c1.Time, c1.Ordinal)
	}
	c2 := bounds[1]
	if c2.Clock != 2 || c2.Flags != EntryFlagHasUntimed|EntryFlagAllUntimed || !c2.AllUntimed() ||
		c2.Time != (model.Window{}) || c2.Ordinal != (model.OrdinalRange{First: 1, Last: 2}) {
		t.Fatalf("clock 2 aggregate = %+v", c2)
	}
}
