// Package lineage defines the bidirectional provenance map written by repack
// and consumed by the trace command.
//
// A Document binds a derived (repacked or cropped) archive to the exact source
// archive it was produced from. Every retained sample has one Record carrying
// its stable identity (clock and ordinal), its displayed clock/tick/time/raw
// bits and the physical positions on both sides. The document is emitted as a
// JSON sidecar ("source information") and a compact JSON copy is stored inside
// the derived archive as a role-5 lineage frame.
package lineage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"quillspan/internal/model"
)

const (
	// Kind is the stable JSON document discriminator.
	Kind = "quillspan-lineage"
	// Version is the lineage document format revision.
	Version = 1
)

// Document is the complete source map for one derived archive.
type Document struct {
	Kind    string   `json:"kind"`
	Version int      `json:"version"`
	Source  Source   `json:"source"`
	Derived Derived  `json:"derived"`
	Crop    Crop     `json:"crop"`
	Records []Record `json:"records"`
	Counts  Counts   `json:"counts"`
}

// Source identifies the archive the mapping was built from.
type Source struct {
	// Path is the source path as supplied on the repack command line.
	Path string `json:"path,omitempty"`
	// SHA256 is the digest of the exact source file bytes.
	SHA256 string `json:"sha256,omitempty"`
	// Size is the source file size in bytes.
	Size int64 `json:"size,omitempty"`
	// Revision is the source archive format revision (1 or 2).
	Revision byte `json:"revision,omitempty"`
	// Catalog is the full source clock catalog.
	Catalog []model.Clock `json:"catalog"`
	// Fingerprints are layout-independent per-clock content digests of the
	// whole source archive, produced with the same scheme as fingerprint.
	Fingerprints []ClockPrint `json:"fingerprints,omitempty"`
}

// ClockPrint is one clock's content digest.
type ClockPrint struct {
	Clock   model.Clock `json:"clock"`
	SHA256  string      `json:"sha256"`
	Samples uint64      `json:"samples"`
}

// Derived describes the archive the records point into.
type Derived struct {
	Path     string `json:"path,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Revision byte   `json:"revision"`
	Segments int    `json:"segments"`
}

// Crop records the selection applied while repacking. The zero value means the
// whole archive was retained.
type Crop struct {
	// First and Last are the inclusive projected-time bounds (int64 nanos).
	First int64 `json:"from"`
	Last  int64 `json:"to"`
	// Clocks are the selected clock ids; empty means every clock.
	Clocks []uint32 `json:"clocks,omitempty"`
	// Ordinals is the inclusive ordinal range, when requested.
	Ordinals *model.OrdinalRange `json:"ordinals,omitempty"`
	// SelectedCatalog mirrors repack -selected-catalog.
	SelectedCatalog bool `json:"selected_catalog,omitempty"`
	// AllowGaps mirrors repack -allow-gaps.
	AllowGaps bool `json:"allow_gaps,omitempty"`
}

// Filter reconstructs the model.Filter used by the repack selection.
func (c Crop) Filter() model.Filter {
	f := model.Filter{Window: model.Window{First: c.First, Last: c.Last}}
	if len(c.Clocks) > 0 {
		f.Clocks = make(map[uint32]struct{}, len(c.Clocks))
		for _, id := range c.Clocks {
			f.Clocks[id] = struct{}{}
		}
	}
	if c.Ordinals != nil {
		r := *c.Ordinals
		f.Ordinals = &r
	}
	return f
}

// CropFromFilter builds a Crop descriptor from a repack selection.
func CropFromFilter(f model.Filter, selectedCatalog, allowGaps bool) Crop {
	c := Crop{
		First:           f.Window.First,
		Last:            f.Window.Last,
		SelectedCatalog: selectedCatalog,
		AllowGaps:       allowGaps,
	}
	if len(f.Clocks) > 0 {
		c.Clocks = make([]uint32, 0, len(f.Clocks))
		for id := range f.Clocks {
			c.Clocks = append(c.Clocks, id)
		}
		// Stable ordering keeps documents deterministic.
		sortUint32s(c.Clocks)
	}
	if f.Ordinals != nil {
		r := *f.Ordinals
		c.Ordinals = &r
	}
	return c
}

// Record maps one retained sample between the source and derived archives.
type Record struct {
	Clock     uint32 `json:"clock"`
	ClockName string `json:"clock_name"`
	Ordinal   uint64 `json:"ordinal"`
	Tick      int64  `json:"tick"`
	Time      int64  `json:"time"`
	Bits      string `json:"bits"`
	// Old is the physical position in the source archive.
	Old model.Position `json:"old"`
	// New is the physical position in the derived archive.
	New model.Position `json:"new"`
}

// Key returns the stable point identity.
func (r Record) Key() model.Key { return model.Key{Clock: r.Clock, Ordinal: r.Ordinal} }

// Counts summarizes a document.
type Counts struct {
	Records int `json:"records"`
}

// Document validates its own discriminator and fills derived counts.
func (d *Document) Normalize() error {
	if d.Kind == "" {
		d.Kind = Kind
	}
	if d.Kind != Kind {
		return fmt.Errorf("lineage document kind %q is not %q", d.Kind, Kind)
	}
	if d.Version == 0 {
		d.Version = Version
	}
	if d.Version != Version {
		return fmt.Errorf("unsupported lineage document version %d", d.Version)
	}
	d.Counts.Records = len(d.Records)
	return nil
}

// ByKey returns the record for a point identity.
func (d *Document) ByKey(key model.Key) *Record {
	for i := range d.Records {
		if d.Records[i].Key() == key {
			return &d.Records[i]
		}
	}
	return nil
}

// EncodeJSON renders the document as indented UTF-8 JSON for a sidecar file.
func (d *Document) EncodeJSON() ([]byte, error) {
	if err := d.Normalize(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecodeJSON parses a lineage document.
func DecodeJSON(data []byte) (*Document, error) {
	var d Document
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("lineage document: %w", err)
	}
	if err := d.Normalize(); err != nil {
		return nil, err
	}
	return &d, nil
}

// EncodeFrame renders the body stored in a role-5 lineage frame. The frame
// envelope supplies the magic, role and CRC; the body is the compact document.
func EncodeFrame(d *Document) ([]byte, error) {
	if err := d.Normalize(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// DecodeFrame parses a lineage frame body.
func DecodeFrame(body []byte) (*Document, error) {
	if len(body) == 0 {
		return nil, errors.New("empty lineage frame body")
	}
	var d Document
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, fmt.Errorf("lineage frame: %w", err)
	}
	if err := d.Normalize(); err != nil {
		return nil, err
	}
	return &d, nil
}

// LoadFile reads and decodes a JSON sidecar lineage document.
func LoadFile(path string) (*Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	doc, err := DecodeJSON(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return doc, nil
}

// WriteFile atomically writes a JSON sidecar via a same-directory staged file.
// It is used by callers that manage their own publish ordering; Repack uses the
// archive package pair publisher instead.
func WriteFile(path string, doc *Document) error {
	data, err := doc.EncodeJSON()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".quillspan-lineage-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func sortUint32s(values []uint32) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j-1] > values[j]; j-- {
			values[j-1], values[j] = values[j], values[j-1]
		}
	}
}
