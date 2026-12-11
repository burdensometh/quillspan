package archive

import (
	"errors"
	"fmt"
	"io"
	"math"
	"slices"

	"quillspan/internal/codec"
	"quillspan/internal/framing"
	"quillspan/internal/index"
	"quillspan/internal/lineage"
	"quillspan/internal/model"
)

const maxBufferedSamples = 65536

type WriteOptions struct {
	Version        byte
	SegmentSamples int
	Policy         codec.Policy
}

func DefaultWriteOptions() WriteOptions {
	return WriteOptions{Version: framing.Paged, SegmentSamples: 512, Policy: codec.Balanced}
}

func (o WriteOptions) validate() error {
	if !framing.Supports(o.Version) {
		return errors.New("invalid archive revision")
	}
	if o.SegmentSamples < 1 || o.SegmentSamples > codec.MaxSamples {
		return fmt.Errorf("segment size must be between 1 and %d", codec.MaxSamples)
	}
	return o.Policy.Validate()
}

type WriteReceipt struct {
	Version      byte   `json:"version"`
	Clocks       int    `json:"clocks"`
	Samples      uint64 `json:"samples"`
	Segments     int    `json:"segments"`
	DataBytes    int64  `json:"data_bytes"`
	ArchiveBytes int64  `json:"archive_bytes"`
	TimeBytes    uint64 `json:"time_bytes"`
	OrdinalBytes uint64 `json:"ordinal_bytes"`
	ValueBytes   uint64 `json:"value_bytes"`
}

type bufferedPoint struct {
	sample model.Sample
	// source is the physical position in the archive the point was copied
	// from; zero for points imported from CSV.
	source model.Position
}

type track struct {
	clock  model.Clock
	last   model.Sample
	seen   bool
	queued uint64
	points []bufferedPoint
}

type Writer struct {
	wire     *framing.Writer
	options  WriteOptions
	cat      model.Catalog
	tracks   map[uint32]*track
	entries  []index.Entry
	buffered int
	report   WriteReceipt
	failure  error
	finished bool
	lineage  *lineage.Builder
}

// SetLineage attaches a provenance builder. Every flushed sample then records
// its source position (if any) and its newly assigned physical position.
func (w *Writer) SetLineage(builder *lineage.Builder) {
	w.lineage = builder
}

func NewWriter(target io.Writer, cat model.Catalog, opts WriteOptions) (*Writer, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	clocks := cat.Clocks()
	if len(clocks) == 0 {
		return nil, errors.New("writer requires a clock catalog")
	}
	w := &Writer{
		wire: framing.NewWriter(target), options: opts, cat: cat, tracks: make(map[uint32]*track, len(clocks)),
		report: WriteReceipt{Version: opts.Version, Clocks: len(clocks)},
	}
	for _, clock := range clocks {
		w.tracks[clock.ID] = &track{clock: clock}
	}
	if err := w.wire.Header(opts.Version, cat.Encode()); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Writer) Add(sample model.Sample) error {
	return w.addItem(bufferedPoint{sample: sample})
}

// AddPoint copies a decoded point together with its source physical position,
// which the lineage map uses for the old-side coordinate.
func (w *Writer) AddPoint(point model.Point) error {
	return w.addItem(bufferedPoint{sample: point.Sample, source: point.Source})
}

func (w *Writer) addItem(item bufferedPoint) error {
	if w.finished {
		return errors.New("archive writer already finished")
	}
	if w.failure != nil {
		return w.failure
	}
	w.failure = w.add(item)
	return w.failure
}

func (w *Writer) add(item bufferedPoint) error {
	sample := item.sample
	t, ok := w.tracks[sample.Clock]
	if !ok {
		return fmt.Errorf("sample %s uses an unknown clock", sample.Key())
	}
	if t.seen {
		if err := model.CheckNext(t.last, sample); err != nil {
			return fmt.Errorf("sample %s: %w", sample.Key(), err)
		}
	}
	if _, err := t.clock.Project(sample.Tick); err != nil {
		return fmt.Errorf("sample %s: %w", sample.Key(), err)
	}
	if len(t.points) == 0 {
		t.queued = w.report.Samples
	}
	t.last = sample
	t.seen = true
	t.points = append(t.points, item)
	w.report.Samples++
	w.buffered++
	if len(t.points) == w.options.SegmentSamples {
		return w.flush(t)
	}
	if w.buffered >= maxBufferedSamples {
		oldest, err := w.oldest()
		if err != nil {
			return err
		}
		return w.flush(oldest)
	}
	return nil
}

func (w *Writer) oldest() (*track, error) {
	var earliest *track
	before := uint64(math.MaxUint64)
	for _, t := range w.tracks {
		if len(t.points) > 0 && t.queued < before {
			earliest = t
			before = t.queued
		}
	}
	if earliest == nil {
		return nil, errors.New("no buffered clock available")
	}
	return earliest, nil
}

func (w *Writer) flush(t *track) error {
	if len(w.entries) >= framing.MaxSegments {
		return errors.New("archive segment count exhausted")
	}
	samples := make([]model.Sample, len(t.points))
	for i, item := range t.points {
		samples[i] = item.sample
	}
	body, layout, err := codec.Encode(samples, w.options.Policy)
	if err != nil {
		return err
	}
	id := uint64(len(w.entries) + 1)
	at, h, err := w.wire.Frame(framing.RoleData, id, body)
	if err != nil {
		return err
	}
	entry, err := index.NewEntry(at, h, layout.Summary, t.clock)
	if err != nil {
		return err
	}
	if w.lineage != nil {
		for row, item := range t.points {
			projected, perr := t.clock.Project(item.sample.Tick)
			if perr != nil {
				return fmt.Errorf("lineage time for %s: %w", item.sample.Key(), perr)
			}
			rec := lineage.Record{
				Clock:     item.sample.Clock,
				ClockName: t.clock.Name,
				Ordinal:   item.sample.Ordinal,
				Tick:      item.sample.Tick,
				Time:      projected,
				Bits:      model.HexBits(item.sample.Bits),
				Old:       item.source,
				New:       model.Position{Offset: at, Segment: id, Row: uint32(row)},
			}
			if err := w.lineage.AddRecord(rec); err != nil {
				return err
			}
		}
	}
	w.entries = append(w.entries, entry)
	w.report.TimeBytes += uint64(layout.Widths[0])
	w.report.OrdinalBytes += uint64(layout.Widths[1])
	w.report.ValueBytes += uint64(layout.Widths[2])
	w.buffered -= len(t.points)
	t.points = t.points[:0]
	return nil
}

func (w *Writer) Finish() (WriteReceipt, error) {
	if w.finished {
		return w.report, w.failure
	}
	w.finished = true
	if w.failure == nil {
		w.failure = w.finish()
	}
	return w.report, w.failure
}

func (w *Writer) finish() error {
	pending := make([]*track, 0, len(w.tracks))
	for _, t := range w.tracks {
		if len(t.points) > 0 {
			pending = append(pending, t)
		}
	}
	slices.SortFunc(pending, func(a, b *track) int {
		if a.queued < b.queued {
			return -1
		}
		if a.queued > b.queued {
			return 1
		}
		return 0
	})
	for _, t := range pending {
		if err := w.flush(t); err != nil {
			return err
		}
	}
	w.report.Segments = len(w.entries)
	w.report.DataBytes = w.wire.Position() - framing.HeaderBytes - int64(len(w.cat.Encode()))
	root, dataEnd, err := index.WriteDirectory(w.wire, w.options.Version, w.entries)
	if err != nil {
		return err
	}
	if w.lineage != nil {
		doc := w.lineage.Document()
		doc.Derived.Revision = w.options.Version
		doc.Derived.Segments = len(w.entries)
		body, err := lineage.EncodeFrame(doc)
		if err != nil {
			return err
		}
		if _, _, err := w.wire.Frame(framing.RoleLineage, 0, body); err != nil {
			return err
		}
	}
	if err := index.WriteDirectoryFooter(w.wire, w.options.Version, root, dataEnd, len(w.entries)); err != nil {
		return err
	}
	w.report.ArchiveBytes = w.wire.Position()
	return nil
}

func Import(input io.Reader, output io.Writer, options WriteOptions) (WriteReceipt, error) {
	source := model.NewImport(input)
	cat, err := source.Catalog()
	if err != nil {
		return WriteReceipt{}, err
	}
	target, err := NewWriter(output, cat, options)
	if err != nil {
		return WriteReceipt{}, err
	}
	for {
		point, err := source.Next()
		if errors.Is(err, io.EOF) {
			return target.Finish()
		}
		if err != nil {
			return WriteReceipt{}, err
		}
		if err := target.Add(point); err != nil {
			return WriteReceipt{}, err
		}
	}
}
