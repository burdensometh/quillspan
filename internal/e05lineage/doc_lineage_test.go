package e05lineage

import (
	"strings"
	"testing"

	"quillspan/internal/lineage"
	"quillspan/internal/model"
)

const sampleCSV = `# clock,id,name,origin_ns,ns_per_tick
clock,1,bench-a,0,2
clock,2,bench-b,1,1
# point,clock,ordinal,tick,hex_bits
point,1,4,-1,0000000000000000
point,2,0,-3,7ff8000000000111
point,1,5,0,8000000000000000
point,2,1,-1,fff0000000000000
point,1,8,0,7ff0000000000000
point,2,2,3,7ff0000000000029
point,1,9,2,8000000000000001
point,2,3,4,3ff0000000000000
`

func TestDocumentJSONRoundTripAndCropFilter(t *testing.T) {
	doc := &lineage.Document{
		Source: lineage.Source{Catalog: []model.Clock{{ID: 1, Name: "a", Origin: 0, Step: 2}}},
		Crop:   lineage.CropFromFilter(model.Filter{Window: model.Window{First: 0, Last: 4}, Clocks: map[uint32]struct{}{1: {}}}, false, false),
		Records: []lineage.Record{{
			Clock: 1, ClockName: "a", Ordinal: 5, Tick: 0, Time: 0, Bits: "8000000000000000",
			Old: model.Position{Offset: 90, Segment: 1, Row: 1},
			New: model.Position{Offset: 90, Segment: 1, Row: 0},
		}},
	}
	data, err := doc.EncodeJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"kind": "quillspan-lineage"`) {
		t.Fatalf("sidecar missing kind discriminator:\n%s", data)
	}
	got, err := lineage.DecodeJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != lineage.Version || len(got.Records) != 1 {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if got.Records[0].Old != doc.Records[0].Old || got.Records[0].New != doc.Records[0].New {
		t.Fatalf("positions not preserved: %+v", got.Records[0])
	}
	filter := got.Crop.Filter()
	if !filter.Match(model.Point{Sample: model.Sample{Clock: 1, Ordinal: 5}, Time: 0}) {
		t.Fatal("crop filter should retain time 0")
	}
	if filter.Match(model.Point{Sample: model.Sample{Clock: 1, Ordinal: 4}, Time: -2}) {
		t.Fatal("crop filter should exclude time -2")
	}
	if filter.Match(model.Point{Sample: model.Sample{Clock: 2, Ordinal: 0}, Time: 0}) {
		t.Fatal("crop filter should exclude clock 2")
	}
	if _, err := lineage.DecodeJSON([]byte(`{"kind":"other","version":1}`)); err == nil {
		t.Fatal("foreign lineage kind must be rejected")
	}
}

func TestFrameCodec(t *testing.T) {
	doc := &lineage.Document{
		Source:  lineage.Source{Catalog: []model.Clock{{ID: 1, Name: "a", Origin: 0, Step: 2}}},
		Records: []lineage.Record{{Clock: 1, Ordinal: 1, Old: model.Position{Offset: 1}, New: model.Position{Offset: 2}}},
	}
	body, err := lineage.EncodeFrame(doc)
	if err != nil {
		t.Fatal(err)
	}
	got, err := lineage.DecodeFrame(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Records) != 1 || got.Records[0].New.Offset != 2 {
		t.Fatalf("frame round trip failed: %+v", got)
	}
	// Sidecar decoding rejects unknown fields to catch hand-edited documents.
	_, err = lineage.DecodeJSON([]byte(`{"kind":"quillspan-lineage","version":1,"bogus":true}`))
	if err == nil {
		t.Fatal("unknown field must be rejected")
	}
}
