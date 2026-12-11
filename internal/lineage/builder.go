package lineage

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"

	"quillspan/internal/model"
)

// Builder collects Records while a repack writer assigns new positions and
// finally assembles the immutable Document.
type Builder struct {
	doc     Document
	names   map[uint32]string
	seenKey map[model.Key]struct{}
}

// NewBuilder starts a lineage document with the fixed source/crop metadata.
func NewBuilder(source Source, derived Derived, crop Crop) *Builder {
	b := &Builder{
		doc: Document{
			Kind: Kind, Version: Version,
			Source: source, Derived: derived, Crop: crop,
		},
		names:   make(map[uint32]string, len(source.Catalog)),
		seenKey: make(map[model.Key]struct{}),
	}
	for _, clock := range source.Catalog {
		b.names[clock.ID] = clock.Name
	}
	return b
}

// AddRecord appends one bidirectional mapping. Records are emitted in physical
// derived order; identity keys must be unique.
func (b *Builder) AddRecord(r Record) error {
	if r.ClockName == "" {
		r.ClockName = b.names[r.Clock]
	}
	key := r.Key()
	if _, dup := b.seenKey[key]; dup {
		return fmt.Errorf("duplicate lineage record for %s", key)
	}
	b.seenKey[key] = struct{}{}
	b.doc.Records = append(b.doc.Records, r)
	return nil
}

// Document returns the assembled document (the builder must not be reused).
func (b *Builder) Document() *Document {
	b.doc.Counts.Records = len(b.doc.Records)
	return &b.doc
}

// ClockHash returns the per-clock prefix digest shared with the fingerprint
// command (magic QSC1, origin, step, name length and name).
func ClockHash(clock model.Clock) hash.Hash {
	digest := sha256.New()
	var prefix [22]byte
	copy(prefix[:4], "QSC1")
	binary.LittleEndian.PutUint64(prefix[4:], uint64(clock.Origin))
	binary.LittleEndian.PutUint64(prefix[12:], clock.Step)
	binary.LittleEndian.PutUint16(prefix[20:], uint16(len(clock.Name)))
	_, _ = digest.Write(prefix[:])
	_, _ = digest.Write([]byte(clock.Name))
	return digest
}

// WriteIdentity appends the canonical 32-byte identity representation of a
// point: ordinal, local tick, projected time and complete binary64 bits.
func WriteIdentity(digest hash.Hash, p model.Point) {
	var data [32]byte
	binary.LittleEndian.PutUint64(data[:], p.Ordinal)
	binary.LittleEndian.PutUint64(data[8:], uint64(p.Tick))
	binary.LittleEndian.PutUint64(data[16:], uint64(p.Time))
	binary.LittleEndian.PutUint64(data[24:], p.Bits)
	_, _ = digest.Write(data[:])
}

// Fingerprinter accumulates layout-independent per-clock content digests over
// a physical pass.
type Fingerprinter struct {
	catalog model.Catalog
	states  map[uint32]*fpState
}

type fpState struct {
	hash    hash.Hash
	samples uint64
}

// NewFingerprinter initializes one digest per catalog clock, matching
// query.Digest over an unfiltered archive.
func NewFingerprinter(catalog model.Catalog) *Fingerprinter {
	f := &Fingerprinter{catalog: catalog, states: make(map[uint32]*fpState, len(catalog.Clocks()))}
	for _, clock := range catalog.Clocks() {
		f.states[clock.ID] = &fpState{hash: ClockHash(clock)}
	}
	return f
}

// Observe feeds one physically decoded point into its clock digest.
func (f *Fingerprinter) Observe(p model.Point) {
	state, ok := f.states[p.Clock]
	if !ok {
		// A segment always references a catalog clock; ignore unknown rather
		// than panicking if a caller feeds a filtered subset catalog.
		return
	}
	state.samples++
	WriteIdentity(state.hash, p)
}

// Prints returns digests in catalog (clock id) order, including clocks with no
// observed samples so the result aligns with the fingerprint command output.
func (f *Fingerprinter) Prints() []ClockPrint {
	clocks := f.catalog.Clocks()
	out := make([]ClockPrint, 0, len(clocks))
	for _, clock := range clocks {
		state := f.states[clock.ID]
		print := ClockPrint{Clock: clock}
		if state != nil {
			print.SHA256 = hex.EncodeToString(state.hash.Sum(nil))
			print.Samples = state.samples
		}
		out = append(out, print)
	}
	return out
}
