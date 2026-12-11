package index

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"quillspan/internal/framing"
	"quillspan/internal/model"
)

const (
	pageFixed   = 40
	boundsBytes = 36
	leafMax     = listHeader + LeafEntries*EntryBytes
	rootMax     = listHeader + MaxPages*(pageFixed+LeafEntries*boundsBytes)
	flatMax     = listHeader + framing.MaxSegments*EntryBytes
)

type Page struct {
	Offset    int64         `json:"offset"`
	Bytes     uint32        `json:"bytes"`
	Count     uint32        `json:"segments"`
	DataStart int64         `json:"data_start"`
	DataEnd   int64         `json:"data_end"`
	FirstID   uint64        `json:"first_segment"`
	Clocks    []ClockBounds `json:"clocks"`
}

func (p Page) Matches(filter model.Filter) bool {
	for _, clock := range p.Clocks {
		if filter.AcceptClock(clock.Clock) && filter.Window.Intersects(clock.Time) &&
			(filter.Ordinals == nil || filter.Ordinals.Intersects(clock.Ordinal)) {
			return true
		}
	}
	return false
}

func encodePages(pages []Page) []byte {
	data := make([]byte, listHeader)
	le.PutUint32(data, uint32(len(pages)))
	le.PutUint16(data[4:], pageFixed)
	le.PutUint16(data[6:], boundsBytes)
	for _, p := range pages {
		data = le.AppendUint64(data, uint64(p.Offset))
		data = le.AppendUint32(data, p.Bytes)
		data = le.AppendUint16(data, uint16(p.Count))
		data = le.AppendUint16(data, uint16(len(p.Clocks)))
		data = le.AppendUint64(data, uint64(p.DataStart))
		data = le.AppendUint64(data, uint64(p.DataEnd))
		data = le.AppendUint64(data, p.FirstID)
		for _, clock := range p.Clocks {
			data = le.AppendUint32(data, clock.Clock)
			data = le.AppendUint64(data, uint64(clock.Time.First))
			data = le.AppendUint64(data, uint64(clock.Time.Last))
			data = le.AppendUint64(data, clock.Ordinal.First)
			data = le.AppendUint64(data, clock.Ordinal.Last)
		}
	}
	return data
}

func decodePages(data []byte, start int64, footer framing.Footer, cat model.Catalog) ([]Page, error) {
	if len(data) < listHeader || le.Uint16(data[4:]) != pageFixed || le.Uint16(data[6:]) != boundsBytes {
		return nil, errors.New("invalid page directory header")
	}
	count := le.Uint32(data)
	expect := (footer.Segments + LeafEntries - 1) / LeafEntries
	if count != expect || count > MaxPages {
		return nil, errors.New("page count does not cover segment count")
	}
	data = data[listHeader:]
	pages := make([]Page, 0, count)
	dataOffset, indexOffset := start, footer.DataEnd
	firstID := uint64(1)
	priorClock := make(map[uint32]ClockBounds)
	for i := uint32(0); i < count; i++ {
		n, err := decodePage(data, cat)
		if err != nil {
			return nil, fmt.Errorf("page descriptor %d: %w", i+1, err)
		}
		data = data[pageFixed+len(n.Clocks)*boundsBytes:]
		want := min(LeafEntries, uint32(uint64(footer.Segments)-firstID+1))
		if n.DataStart != dataOffset || n.Offset != indexOffset || n.FirstID != firstID ||
			n.Count != want || n.DataEnd <= n.DataStart || n.DataEnd > footer.DataEnd ||
			n.Bytes != framing.FrameBytes+listHeader+n.Count*EntryBytes ||
			n.Offset > footer.Root || int64(n.Bytes) > footer.Root-n.Offset {
			return nil, fmt.Errorf("page %d does not continue declared archive coverage", i+1)
		}
		for _, current := range n.Clocks {
			if previous, ok := priorClock[current.Clock]; ok &&
				(current.Time.First < previous.Time.Last || current.Ordinal.First <= previous.Ordinal.Last) {
				return nil, fmt.Errorf("page %d rolls back clock %d", i+1, current.Clock)
			}
			priorClock[current.Clock] = current
		}
		dataOffset = n.DataEnd
		indexOffset += int64(n.Bytes)
		firstID += uint64(n.Count)
		pages = append(pages, n)
	}
	if len(data) != 0 || dataOffset != footer.DataEnd || indexOffset != footer.Root {
		return nil, errors.New("directory pages do not span declared extents")
	}
	return pages, nil
}

func decodePage(data []byte, cat model.Catalog) (Page, error) {
	if len(data) < pageFixed {
		return Page{}, errors.New("short page descriptor")
	}
	count, clocks := uint32(le.Uint16(data[12:])), int(le.Uint16(data[14:]))
	if count == 0 || count > LeafEntries || clocks == 0 || clocks > int(count) ||
		len(data)-pageFixed < clocks*boundsBytes {
		return Page{}, errors.New("invalid page clock or entry count")
	}
	offset, start, end := le.Uint64(data), le.Uint64(data[16:]), le.Uint64(data[24:])
	if offset > math.MaxInt64 || start > math.MaxInt64 || end > math.MaxInt64 {
		return Page{}, errors.New("page extent exceeds signed address space")
	}
	page := Page{
		Offset: int64(offset), Bytes: le.Uint32(data[8:]), Count: count,
		DataStart: int64(start), DataEnd: int64(end), FirstID: le.Uint64(data[32:]),
		Clocks: make([]ClockBounds, 0, clocks),
	}
	data = data[pageFixed:]
	lastID := uint32(0)
	for i := 0; i < clocks; i++ {
		id := le.Uint32(data)
		_, known := cat.ByID(id)
		if !known || id <= lastID {
			return Page{}, errors.New("page clocks missing, repeated or out of order")
		}
		clock := ClockBounds{
			Clock:   id,
			Time:    model.Window{First: int64(le.Uint64(data[4:])), Last: int64(le.Uint64(data[12:]))},
			Ordinal: model.OrdinalRange{First: le.Uint64(data[20:]), Last: le.Uint64(data[28:])},
		}
		if clock.Time.First > clock.Time.Last || clock.Ordinal.First > clock.Ordinal.Last {
			return Page{}, errors.New("reversed page clock bounds")
		}
		page.Clocks = append(page.Clocks, clock)
		lastID = id
		data = data[boundsBytes:]
	}
	return page, nil
}

type Directory struct {
	flat  []Entry
	pages []Page
}

func Load(session *framing.Session, footer framing.Footer, start, end int64, cat model.Catalog) (Directory, error) {
	header, err := session.ReadFrameHeader(footer.Root, end)
	if err != nil {
		return Directory{}, err
	}
	if header.Total() != end-footer.Root {
		return Directory{}, errors.New("directory terminator does not meet footer")
	}
	switch footer.Version {
	case framing.Legacy:
		if header.Kind != framing.RoleFlat {
			return Directory{}, errors.New("wrong role for flat directory")
		}
		buf, err := session.Body(footer.Root, header, flatMax)
		if err != nil {
			return Directory{}, err
		}
		flat, err := decodeEntries(buf, framing.MaxSegments, 1, start, footer.DataEnd, cat)
		if err != nil {
			return Directory{}, err
		}
		if len(flat) != int(footer.Segments) {
			return Directory{}, errors.New("flat directory count differs from footer")
		}
		return Directory{flat: flat}, nil
	case framing.Paged:
		if header.Kind != framing.RoleRoot {
			return Directory{}, errors.New("wrong role for paged directory")
		}
		buf, err := session.Body(footer.Root, header, rootMax)
		if err != nil {
			return Directory{}, err
		}
		pages, err := decodePages(buf, start, footer, cat)
		return Directory{pages: pages}, err
	default:
		return Directory{}, errors.New("unknown archive directory revision")
	}
}

func (d Directory) Pages() []Page {
	out := slices.Clone(d.pages)
	for i := range out {
		out[i].Clocks = slices.Clone(out[i].Clocks)
	}
	return out
}

// EntriesForIDs returns entries for the named segment ids, reading only the
// leaves that cover them. A flat directory filters its in-memory list. The
// returned entries stay in ascending segment-id order.
func (d Directory) EntriesForIDs(session *framing.Session, cat model.Catalog, ids map[uint64]struct{}) ([]Entry, Work, error) {
	if d.flat != nil {
		work := Work{EntriesConsidered: uint64(len(d.flat))}
		out := make([]Entry, 0, len(ids))
		for _, e := range d.flat {
			if _, wanted := ids[e.ID]; wanted {
				out = append(out, e)
			}
		}
		return out, work, nil
	}
	work := Work{PagesConsidered: uint64(len(d.pages))}
	out := make([]Entry, 0, len(ids))
	for i, page := range d.pages {
		first := page.FirstID
		last := first + uint64(page.Count) - 1
		pageWanted := false
		for id := range ids {
			if first <= id && id <= last {
				pageWanted = true
				break
			}
		}
		if !pageWanted {
			continue
		}
		work.PagesRead++
		entries, err := d.readLeaf(session, i, cat)
		if err != nil {
			return nil, work, &PageError{Page: i + 1, Offset: page.Offset, Err: err}
		}
		for _, e := range entries {
			work.EntriesConsidered++
			if _, wanted := ids[e.ID]; wanted {
				out = append(out, e)
			}
		}
	}
	return out, work, nil
}

func (d Directory) readLeaf(session *framing.Session, i int, cat model.Catalog) ([]Entry, error) {
	page := d.pages[i]
	header, err := session.ReadFrameHeader(page.Offset, page.Offset+int64(page.Bytes))
	if err != nil {
		return nil, err
	}
	if header.Kind != framing.RoleLeaf || header.ID != uint64(i+1) || header.Total() != int64(page.Bytes) {
		return nil, errors.New("page header disagrees with root")
	}
	body, err := session.Body(page.Offset, header, leafMax)
	if err != nil {
		return nil, err
	}
	entries, err := decodeEntries(body, LeafEntries, page.FirstID, page.DataStart, page.DataEnd, cat)
	if err != nil {
		return nil, err
	}
	if len(entries) != int(page.Count) || !slices.Equal(summarize(entries), page.Clocks) {
		return nil, errors.New("page entries disagree with root clock bounds")
	}
	return entries, nil
}

type Work struct {
	PagesConsidered   uint64 `json:"pages_considered"`
	PagesRead         uint64 `json:"pages_read"`
	EntriesConsidered uint64 `json:"entries_considered"`
}

type PageError struct {
	Page   int
	Offset int64
	Err    error
}

func (e *PageError) Error() string {
	return fmt.Sprintf("directory page %d at byte %d: %v", e.Page, e.Offset, e.Err)
}

func (e *PageError) Unwrap() error {
	return e.Err
}

func (d Directory) Select(session *framing.Session, cat model.Catalog, filter model.Filter) ([]Entry, Work, error) {
	var work Work
	var picked []Entry
	visit := func(entries []Entry) {
		for _, e := range entries {
			work.EntriesConsidered++
			if e.Matches(filter) {
				picked = append(picked, e)
			}
		}
	}
	visit(d.flat)
	for i, p := range d.pages {
		work.PagesConsidered++
		if !p.Matches(filter) {
			continue
		}
		work.PagesRead++
		entries, err := d.readLeaf(session, i, cat)
		if err != nil {
			return nil, work, &PageError{Page: i + 1, Offset: p.Offset, Err: err}
		}
		visit(entries)
	}
	return picked, work, nil
}

func Write(writer *framing.Writer, version byte, entries []Entry) error {
	dataEnd := writer.Position()
	if len(entries) > framing.MaxSegments {
		return errors.New("directory exceeds segment limit")
	}
	var root int64
	switch version {
	case framing.Legacy:
		var err error
		root, _, err = writer.Frame(framing.RoleFlat, 0, encodeEntries(entries))
		if err != nil {
			return err
		}
	case framing.Paged:
		pages := make([]Page, 0, (len(entries)+LeafEntries-1)/LeafEntries)
		for start := 0; start < len(entries); start += LeafEntries {
			batch := entries[start:min(start+LeafEntries, len(entries))]
			at, header, err := writer.Frame(framing.RoleLeaf, uint64(len(pages)+1), encodeEntries(batch))
			if err != nil {
				return err
			}
			pages = append(pages, Page{
				Offset: at, Bytes: uint32(header.Total()), Count: uint32(len(batch)),
				DataStart: batch[0].Offset, DataEnd: batch[len(batch)-1].End(),
				FirstID: batch[0].ID, Clocks: summarize(batch),
			})
		}
		var err error
		root, _, err = writer.Frame(framing.RoleRoot, 0, encodePages(pages))
		if err != nil {
			return err
		}
	default:
		return errors.New("cannot write unknown directory revision")
	}
	return writer.Footer(framing.Footer{
		Version: version, Root: root, DataEnd: dataEnd, ArchiveBytes: writer.Position() + framing.FooterBytes,
		Segments: uint32(len(entries)),
	})
}
