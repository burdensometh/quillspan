package archive

import (
	"context"
	"errors"
	"fmt"

	"quillspan/internal/bitindex"
	"quillspan/internal/framing"
	"quillspan/internal/index"
	"quillspan/internal/model"
)

// IndexIdentity reports the archive fields a sidecar is bound to.
func (a *Archive) IndexIdentity() (bitindex.Identity, error) {
	if !a.footerOK {
		return bitindex.Identity{}, errors.New("archive footer is not usable; cannot bind a bit index")
	}
	return bitindex.Identity{
		ArchiveSize: a.source.Size(),
		DataEnd:     a.footer.DataEnd,
		Segments:    a.footer.Segments,
	}, nil
}

// BuildBitIndex reconstructs every data segment physically and records the
// exact bit patterns each one contains. A segment that cannot be decoded is
// marked missing in the index (a mandatory lookup candidate) rather than
// dropped, so later lookups still visit it and can report a possible gap.
func (a *Archive) BuildBitIndex(ctx context.Context, readLimit uint64, scanLimit int64) (*bitindex.Index, Result, error) {
	opts := DefaultOptions()
	opts.Physical = true
	opts.ReadLimit = readLimit
	opts.ScanLimit = scanLimit
	builder := bitindex.NewBuilder()
	result, err := a.Visit(ctx, opts, func(s Segment) error {
		return builder.Add(s.Entry.ID, s.Entry.Offset, s.Entry.Bytes, s.Entry.Clock, s.Points)
	})
	// Register every data segment the physical pass could not decode so the
	// index retains the full segment id range. The issue carries the frame's
	// byte extent; segment id is zero only when the boundary itself was lost.
	for _, issue := range result.Issues {
		if !issue.Data || issue.Stage != "physical-segment" || issue.Segment == 0 {
			continue
		}
		var frameBytes uint32
		if issue.End > issue.Offset {
			frameBytes = uint32(issue.End - issue.Offset)
		}
		if markErr := builder.MarkMissing(issue.Segment, issue.Offset, frameBytes); markErr != nil {
			return nil, result, markErr
		}
	}
	if err != nil && !isStop(err) {
		return nil, result, err
	}
	ix, buildErr := builder.Build()
	if buildErr != nil {
		return nil, result, buildErr
	}
	return ix, result, err
}

// LocateReport describes one exact bit-pattern lookup.
type LocateReport struct {
	Strategy             string              `json:"strategy"`
	Complete             bool                `json:"complete"`
	WantedPatterns       []string            `json:"wanted_patterns"`
	MatchedSamples       uint64              `json:"matched_samples"`
	TotalSegments        uint64              `json:"total_segments"`
	CandidateSegments    uint64              `json:"candidate_segments"`
	VisitedSegments      uint64              `json:"visited_segments"`
	ReadableSegments     uint64              `json:"readable_segments"`
	UnreadableCandidates []UnreadableSegment `json:"unreadable_candidates,omitempty"`
	Issues               []Issue             `json:"issues,omitempty"`
	SuppressedIssues     uint64              `json:"suppressed_issues,omitempty"`
	Directory            index.Work          `json:"directory"`
	IO                   framing.Metrics     `json:"io"`
}

// UnreadableSegment names a still-possible candidate whose body could not be
// decoded, so matching points inside it may be missing from the output.
type UnreadableSegment struct {
	Segment uint64 `json:"segment"`
	Offset  int64  `json:"offset"`
	End     int64  `json:"end"`
	Detail  string `json:"detail"`
}

func (r *LocateReport) add(issue Issue) {
	if issue.Data {
		r.Complete = false
	}
	if len(r.Issues) < maxIssues {
		r.Issues = append(r.Issues, issue)
	} else {
		r.SuppressedIssues++
	}
}

// Locate finds points whose complete binary64 representation equals one of the
// wanted raw patterns. Patterns are exact 64-bit values, which distinguishes
// signed zeros and individual NaN payloads. With a usable sidecar only
// candidate segments are decoded; otherwise every data segment is read
// physically. Emitted points already satisfy the clock/time/ordinal filter.
func (a *Archive) Locate(ctx context.Context, want []uint64, opts Options, emit func(model.Point) error) (LocateReport, error) {
	report := LocateReport{Complete: true}
	wantSet := make(map[uint64]struct{}, len(want))
	for _, bits := range want {
		if _, dup := wantSet[bits]; !dup {
			report.WantedPatterns = append(report.WantedPatterns, model.HexBits(bits))
		}
		wantSet[bits] = struct{}{}
	}
	if err := opts.Filter.Validate(a.catalog); err != nil {
		return report, err
	}
	if opts.ScanLimit < 0 || opts.ScanLimit > framing.MaxScanBytes {
		return report, errors.New("invalid physical scan budget")
	}

	var ix *bitindex.Index
	if !opts.Physical {
		ix = a.loadBitIndex(&report)
	}
	session := a.source.Session(ctx, opts.ReadLimit)
	var err error
	if ix != nil {
		report.Strategy = "bitindex"
		err = a.locateIndexed(ix, wantSet, opts, session, &report, emit)
	} else {
		report.Strategy = "physical"
		err = a.locatePhysical(wantSet, opts, session, &report, emit)
	}
	report.IO = session.Metrics()
	if err != nil {
		report.Complete = false
	}
	return report, err
}

func (a *Archive) loadBitIndex(report *LocateReport) *bitindex.Index {
	if a.path == "" {
		return nil
	}
	identity, err := a.IndexIdentity()
	if err != nil {
		report.add(Issue{Stage: "bitindex", Detail: err.Error(), Data: false})
		return nil
	}
	ix, err := bitindex.Load(a.path, identity)
	if err == nil {
		return ix
	}
	if !errors.Is(err, bitindex.ErrMissing) {
		report.add(Issue{Stage: "bitindex", Offset: identity.DataEnd, Detail: err.Error(), Data: false})
	}
	return nil
}

// locateIndexed reads only the segments named by the bit index as candidates,
// intersected with the clock/time/ordinal filter via the directory entries.
func (a *Archive) locateIndexed(ix *bitindex.Index, want map[uint64]struct{}, opts Options,
	session *framing.Session, report *LocateReport, emit func(model.Point) error) error {
	candidateIDs, _ := ix.Lookup(want)
	candidate := make(map[uint64]struct{}, len(candidateIDs))
	for _, id := range candidateIDs {
		candidate[id] = struct{}{}
	}
	report.TotalSegments = uint64(len(ix.Segments()))
	report.CandidateSegments = uint64(len(candidate))

	if !a.directoryOK {
		// No directory to map candidates to physical offsets: degrade safely.
		report.add(Issue{Stage: "directory", Detail: "usable directory required to address bit-index candidates; using physical scan", Data: false})
		report.Strategy = "physical"
		return a.locatePhysical(want, opts, session, report, emit)
	}
	entries, work, err := a.directory.EntriesForIDs(session, a.catalog, candidate)
	report.Directory = work
	if err != nil {
		if isStop(err) {
			return err
		}
		report.add(newIssue(a.footer.Root, 0, "directory", err, false))
		report.Strategy = "physical"
		return a.locatePhysical(want, opts, session, report, emit)
	}
	resolved := make(map[uint64]struct{}, len(entries))
	for _, entry := range entries {
		if err := session.Check(); err != nil {
			return err
		}
		resolved[entry.ID] = struct{}{}
		if !entry.Matches(opts.Filter) {
			continue
		}
		if err := a.readCandidate(entry, want, opts, session, report, emit); err != nil {
			return err
		}
	}
	// A candidate the directory cannot address was never examined; flag it as
	// a possible miss rather than silently excluding it.
	for id := range candidate {
		if _, ok := resolved[id]; ok {
			continue
		}
		report.add(Issue{
			Stage: "directory", Segment: id,
			Detail: "candidate segment is absent from the usable directory and was not read",
			Data:   true,
		})
	}
	return nil
}

// locatePhysical walks every data segment, mirroring the recovery behaviour of
// a normal physical visit: an unreadable frame is reported with its extent and
// the walk resynchronises at the next credible envelope.
func (a *Archive) locatePhysical(want map[uint64]struct{}, opts Options,
	session *framing.Session, report *LocateReport, emit func(model.Point) error) error {
	end := a.source.Size()
	if a.footerOK {
		end = a.footer.DataEnd
		report.TotalSegments = uint64(a.footer.Segments)
	}
	w := &locateWalk{
		archive: a, session: session, opts: opts, report: report, want: want,
		extent: end, clocks: make(map[uint32]model.Sample),
		scanRemaining: opts.ScanLimit,
	}
	report.CandidateSegments = report.TotalSegments
	for at := a.head.DataStart(); at < end; {
		next, done, err := w.step(at, emit)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		at = next
	}
	if a.footerOK && w.frames != uint64(a.footer.Segments) {
		report.add(newIssue(end, 0, "segment-count",
			fmt.Errorf("found %d frames, footer declares %d", w.frames, a.footer.Segments), true))
	}
	if !a.footerOK {
		report.add(newIssue(end, 0, "unsealed", errors.New("end of data was not independently located"), true))
	}
	return nil
}

// readCandidate decodes one indexed candidate and emits its matching points.
// A decode failure is recorded as an unreadable candidate rather than
// aborting; a stop error (cancellation or read budget) is returned.
func (a *Archive) readCandidate(entry index.Entry, want map[uint64]struct{}, opts Options,
	session *framing.Session, report *LocateReport, emit func(model.Point) error) error {
	report.VisitedSegments++
	header, err := session.ReadFrameHeader(entry.Offset, entry.End())
	if err == nil && (header.Kind != framing.RoleData || header.ID != entry.ID || header.Total() != int64(entry.Bytes)) {
		err = errors.New("data envelope differs from selected directory entry")
	}
	var segment Segment
	if err == nil {
		segment, err = a.readSegment(session, entry.Offset, header)
	}
	if err == nil && segment.Entry != entry {
		err = errors.New("reconstructed segment differs from selected directory entry")
	}
	if err != nil {
		if isStop(err) {
			return err
		}
		issue := newIssue(entry.Offset, entry.ID, "indexed-segment", err, true)
		issue.End = entry.End()
		report.add(issue)
		report.UnreadableCandidates = append(report.UnreadableCandidates, UnreadableSegment{
			Segment: entry.ID, Offset: entry.Offset, End: entry.End(), Detail: err.Error(),
		})
		return nil
	}
	report.ReadableSegments++
	emitMatching(segment, want, opts.Filter, report, emit)
	return nil
}

func emitMatching(segment Segment, want map[uint64]struct{}, filter model.Filter,
	report *LocateReport, emit func(model.Point) error) {
	for _, p := range segment.Points {
		if _, hit := want[p.Bits]; !hit {
			continue
		}
		if !filter.Match(p) {
			continue
		}
		if err := emit(p); err != nil {
			return
		}
		report.MatchedSamples++
	}
}
