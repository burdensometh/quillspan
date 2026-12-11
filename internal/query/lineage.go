package query

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"quillspan/internal/archive"
	"quillspan/internal/lineage"
	"quillspan/internal/model"
)

// Lookup statuses reported by the trace engine.
const (
	StatusMatched         = "matched"
	StatusOutsideCrop     = "outside-crop"
	StatusNotRetained     = "not-retained"
	StatusUnmapped        = "unmapped"
	StatusSourceMismatch  = "source-mismatch"
	StatusUnreadable      = "segment-unreadable"
	StatusVerifyFailed    = "verification-failed"
	StatusAllVerified     = "verified"
	StatusAllVerifyFailed = "verification-failed"
)

// Direction selects which side a coordinate/identity query starts from.
const (
	DirectionNewToOld = "new-to-old"
	DirectionOldToNew = "old-to-new"
)

// TraceQuery describes one point lookup. Offset/Row use the same coordinate
// convention as the segment command (envelope byte offset and zero-based row).
type TraceQuery struct {
	Direction string
	Offset    int64
	Row       int
	Key       *model.Key
}

// HasCoordinate reports whether a physical coordinate was supplied. Valid
// segment envelopes start after the 32-byte header and clock catalog, so a
// non-positive offset marks an unused coordinate; zero-value callers that set
// Key are therefore treated as identity queries.
func (q TraceQuery) HasCoordinate() bool { return q.Offset > 0 && q.Row >= 0 }

// SourceCheck is the explicit rejection mechanism for a wrong source archive.
type SourceCheck struct {
	Provided        bool   `json:"provided"`
	Checked         bool   `json:"checked"`
	CatalogMatch    bool   `json:"catalog_match"`
	FileMatch       bool   `json:"file_match"`
	ContentMatch    bool   `json:"content_match"`
	Accepted        bool   `json:"accepted"`
	RecordedSHA256  string `json:"recorded_sha256,omitempty"`
	CandidateSHA256 string `json:"candidate_sha256,omitempty"`
	Detail          string `json:"detail,omitempty"`
}

// Checks records the field-by-field correspondence between the two sides.
type Checks struct {
	Key         bool `json:"key"`
	Clock       bool `json:"clock"`
	Ordinal     bool `json:"ordinal"`
	Tick        bool `json:"tick"`
	Time        bool `json:"time"`
	Bits        bool `json:"bits"`
	NewPosition bool `json:"new_position"`
	OldPosition bool `json:"old_position"`
	Correspond  bool `json:"correspond"`
	All         bool `json:"all"`
}

// TraceReply is the JSON answer to one point lookup.
type TraceReply struct {
	OK        bool            `json:"ok"`
	Status    string          `json:"status"`
	Direction string          `json:"direction,omitempty"`
	Source    *SourceCheck    `json:"source,omitempty"`
	Query     json.RawMessage `json:"query,omitempty"`
	New       *Row            `json:"new,omitempty"`
	Old       *Row            `json:"old,omitempty"`
	Record    *lineage.Record `json:"record,omitempty"`
	Checks    *Checks         `json:"checks,omitempty"`
	Crop      *lineage.Crop   `json:"crop,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Issue     *archive.Issue  `json:"issue,omitempty"`
}

// VerifySource binds a candidate original archive to the lineage document using
// the exact file digest, the clock catalog and the layout-independent content
// fingerprints. Any disagreement means the candidate is not the recorded
// source and must be rejected.
func VerifySource(ctx context.Context, doc *lineage.Document, src *archive.Archive) SourceCheck {
	check := SourceCheck{Provided: true, Checked: true, RecordedSHA256: doc.Source.SHA256}
	check.CatalogMatch = slices.Equal(doc.Source.Catalog, src.Catalog().Clocks())

	if doc.Source.SHA256 != "" {
		if sum, _, ok := src.FileIdentity(); ok {
			check.CandidateSHA256 = sum
			check.FileMatch = sum == doc.Source.SHA256
		}
	} else {
		// Documents produced through the in-memory API have no file digest;
		// the content fingerprints remain the binding.
		check.FileMatch = true
	}

	if len(doc.Source.Fingerprints) > 0 {
		fp, err := Digest(ctx, src, archive.DefaultOptions())
		if err == nil {
			got := make(map[uint32]string, len(fp.Clocks))
			for _, cd := range fp.Clocks {
				got[cd.Clock.ID] = cd.SHA256
			}
			check.ContentMatch = len(got) == len(doc.Source.Fingerprints)
			for _, printed := range doc.Source.Fingerprints {
				if got[printed.Clock.ID] != printed.SHA256 {
					check.ContentMatch = false
					break
				}
			}
		}
	} else {
		check.ContentMatch = true
	}

	check.Accepted = check.CatalogMatch && check.FileMatch && check.ContentMatch
	if !check.Accepted {
		switch {
		case !check.CatalogMatch:
			check.Detail = "source catalog mismatch: candidate clock catalog differs from the lineage source"
		case !check.FileMatch:
			check.Detail = fmt.Sprintf("source file SHA-256 mismatch: candidate %s != recorded %s", check.CandidateSHA256, check.RecordedSHA256)
		case !check.ContentMatch:
			check.Detail = "source content fingerprint mismatch: candidate sample stream differs from the lineage source"
		}
	}
	return check
}

func pointAtCoordinate(ctx context.Context, a *archive.Archive, offset int64, row int) (*Row, *archive.Issue, error) {
	result, err := a.SegmentAt(ctx, offset, 0)
	if err != nil {
		return nil, nil, err
	}
	if result.Issue != nil {
		return nil, result.Issue, nil
	}
	if result.Segment == nil {
		issue := archive.Issue{Stage: "position", Offset: offset, Detail: "no data segment decoded at offset"}
		return nil, &issue, nil
	}
	point, err := result.Segment.PointAt(uint32(row))
	if err != nil {
		rowCopy := row
		issue := archive.Issue{Stage: "row", Offset: offset, Row: &rowCopy, Detail: err.Error()}
		return nil, &issue, nil
	}
	rowValue := NewRow(point)
	return &rowValue, nil, nil
}

func findByIdentity(ctx context.Context, a *archive.Archive, key model.Key) (*Row, bool, error) {
	opts := archive.DefaultOptions()
	opts.Physical = true
	opts.Filter.Clocks = map[uint32]struct{}{key.Clock: {}}
	opts.Filter.Ordinals = &model.OrdinalRange{First: key.Ordinal, Last: key.Ordinal}
	var found *Row
	report, err := Read(ctx, a, Selection{Options: opts, Order: Physical, Limit: 2}, func(p model.Point) error {
		row := NewRow(p)
		found = &row
		return nil
	})
	if err != nil {
		return found, report.Scan.Complete, err
	}
	return found, report.Scan.Complete, nil
}

func rowToPoint(r *Row) model.Point {
	bits, _ := model.ParseBits(r.Bits)
	return model.Point{
		Sample: model.Sample{Clock: r.Clock, Ordinal: r.Ordinal, Tick: r.Tick, Bits: bits},
		Time:   r.Time,
		Source: r.Source,
	}
}

func recordRow(rec *lineage.Record, pos model.Position) *Row {
	bits, _ := model.ParseBits(rec.Bits)
	row := NewRow(model.Point{
		Sample: model.Sample{Clock: rec.Clock, Ordinal: rec.Ordinal, Tick: rec.Tick, Bits: bits},
		Time:   rec.Time,
		Source: pos,
	})
	return &row
}

// compareWitness checks every displayed coordinate against the stored record
// and, when both live rows are available, that the two archives agree.
func compareWitness(newRow, oldRow *Row, rec *lineage.Record) *Checks {
	checks := &Checks{}
	recordBits, err := model.ParseBits(rec.Bits)
	if err != nil {
		recordBits = 0
	}
	bitsHex := model.HexBits(recordBits)
	observe := func(r *Row, position model.Position, positionOK *bool) {
		if r == nil {
			return
		}
		checks.Clock = r.Clock == rec.Clock
		checks.Ordinal = r.Ordinal == rec.Ordinal
		checks.Tick = r.Tick == rec.Tick
		checks.Time = r.Time == rec.Time
		checks.Bits = r.Bits == bitsHex
		*positionOK = r.Source == position
	}
	var newPosOK, oldPosOK bool
	observe(newRow, rec.New, &newPosOK)
	observe(oldRow, rec.Old, &oldPosOK)
	checks.NewPosition = newPosOK
	checks.OldPosition = oldPosOK
	checks.Key = checks.Clock && checks.Ordinal
	checks.Correspond = newRow != nil && oldRow != nil &&
		newRow.Clock == oldRow.Clock && newRow.Ordinal == oldRow.Ordinal &&
		newRow.Tick == oldRow.Tick && newRow.Time == oldRow.Time && newRow.Bits == oldRow.Bits
	checks.All = checks.Key && checks.Clock && checks.Ordinal && checks.Tick && checks.Time &&
		checks.Bits && checks.NewPosition && checks.OldPosition &&
		(newRow == nil || oldRow == nil || checks.Correspond)
	return checks
}

// TraceOne resolves a single new-side or old-side location. A coordinate query
// uses Offset/Row (use -1 for an unused coordinate); an identity query sets
// Key. The supplied input row is itself read live from the named archive and its
// physical position is checked against the record, so a stale or wrong
// offset/row is detected rather than trusted.
func TraceOne(ctx context.Context, derived, source *archive.Archive, doc *lineage.Document, query TraceQuery) TraceReply {
	reply := TraceReply{OK: true, Crop: &doc.Crop, Direction: query.Direction}
	if raw, err := json.Marshal(query); err == nil {
		reply.Query = raw
	}
	if source != nil {
		check := VerifySource(ctx, doc, source)
		reply.Source = &check
		if !check.Accepted {
			reply.OK = false
			reply.Status = StatusSourceMismatch
			reply.Reason = check.Detail
			return reply
		}
	}

	oldDirection := query.Direction == DirectionOldToNew

	// Resolve the user-supplied input point on the appropriate side.
	var input *Row
	switch {
	case query.HasCoordinate():
		side := derived
		if oldDirection {
			side = source
		}
		if side == nil {
			return traceFailure(reply, StatusSourceMismatch, "old-to-new lookup requires the source archive")
		}
		row, issue, err := pointAtCoordinate(ctx, side, query.Offset, query.Row)
		if err != nil {
			return traceFailure(reply, StatusUnreadable, err.Error())
		}
		if issue != nil {
			reply.Issue = issue
			return traceFailure(reply, StatusUnreadable, issue.Detail)
		}
		input = row
	case query.Key != nil:
		side := derived
		if oldDirection {
			side = source
		}
		if side == nil {
			return traceFailure(reply, StatusSourceMismatch, "old-to-new identity lookup requires the source archive")
		}
		row, _, err := findByIdentity(ctx, side, *query.Key)
		if err != nil {
			return traceFailure(reply, StatusUnreadable, err.Error())
		}
		if row == nil {
			return traceFailure(reply, StatusUnmapped, "no point with the requested identity exists on the input side")
		}
		input = row
	default:
		return traceFailure(reply, StatusVerifyFailed, "trace requires a coordinate, identity key or -all")
	}

	key := model.Key{Clock: input.Clock, Ordinal: input.Ordinal}

	if !oldDirection {
		// New location -> original location. The input row is the live new-side
		// point; its Source must equal the record's New position.
		reply.New = input
		rec := doc.ByKey(key)
		if rec == nil {
			return traceFailure(reply, StatusUnmapped, "the new point has no record in the lineage map")
		}
		reply.Record = rec
		var liveOld *Row
		if source != nil {
			row, issue, err := pointAtCoordinate(ctx, source, rec.Old.Offset, int(rec.Old.Row))
			if err != nil {
				return traceFailure(reply, StatusUnreadable, err.Error())
			}
			if issue != nil {
				reply.Issue = issue
				return traceFailure(reply, StatusUnreadable, "recorded old position is unreadable: "+issue.Detail)
			}
			liveOld = row
			reply.Old = row
		} else {
			liveOld = recordRow(rec, rec.Old)
			reply.Old = liveOld
		}
		checks := compareWitness(input, liveOld, rec)
		reply.Checks = checks
		if checks.All {
			reply.Status = StatusMatched
			return reply
		}
		return traceFailure(reply, StatusVerifyFailed, "displayed fields or positions do not correspond across the two archives")
	}

	// Original location -> new location, or an explicit out-of-crop answer.
	reply.Old = input
	if !doc.Crop.Filter().Match(rowToPoint(input)) {
		reply.Status = StatusOutsideCrop
		reply.Reason = explainOutsideCrop(input, &doc.Crop)
		return reply
	}
	rec := doc.ByKey(key)
	if rec == nil {
		reply.Status = StatusNotRetained
		reply.Reason = "point lies inside the crop selection but is absent from the published lineage records"
		return reply
	}
	reply.Record = rec
	liveNew, issue, err := pointAtCoordinate(ctx, derived, rec.New.Offset, int(rec.New.Row))
	if err != nil {
		return traceFailure(reply, StatusUnreadable, err.Error())
	}
	if issue != nil {
		reply.Issue = issue
		return traceFailure(reply, StatusUnreadable, "recorded new position is unreadable: "+issue.Detail)
	}
	reply.New = liveNew
	checks := compareWitness(liveNew, input, rec)
	reply.Checks = checks
	if checks.All {
		reply.Status = StatusMatched
		return reply
	}
	return traceFailure(reply, StatusVerifyFailed, "displayed fields or positions do not correspond across the two archives")
}

func traceFailure(reply TraceReply, status, reason string) TraceReply {
	reply.OK = false
	reply.Status = status
	reply.Reason = reason
	return reply
}

func explainOutsideCrop(r *Row, crop *lineage.Crop) string {
	switch {
	case r.Time < crop.First:
		return fmt.Sprintf("projected time %d is before crop start %d", r.Time, crop.First)
	case r.Time > crop.Last:
		return fmt.Sprintf("projected time %d is after crop end %d", r.Time, crop.Last)
	case len(crop.Clocks) > 0 && !containsUint32(crop.Clocks, r.Clock):
		return fmt.Sprintf("clock %d is not among the cropped clocks", r.Clock)
	case crop.Ordinals != nil && !crop.Ordinals.Contains(r.Ordinal):
		return fmt.Sprintf("ordinal %d is outside cropped ordinal range %d:%d", r.Ordinal, crop.Ordinals.First, crop.Ordinals.Last)
	default:
		return "point does not match the crop selection"
	}
}

func containsUint32(values []uint32, want uint32) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// TraceItem is one record in a full-document verification report.
type TraceItem struct {
	Status string          `json:"status"`
	Record *lineage.Record `json:"record"`
	New    *Row            `json:"new,omitempty"`
	Old    *Row            `json:"old,omitempty"`
	Checks *Checks         `json:"checks,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

// TraceSummary counts verified records.
type TraceSummary struct {
	Records        int          `json:"records"`
	Verified       int          `json:"verified"`
	Failed         int          `json:"failed"`
	NewSideRead    int          `json:"new_side_read"`
	OldSideRead    int          `json:"old_side_read"`
	SourceCheck    *SourceCheck `json:"source,omitempty"`
	SourceComplete bool         `json:"source_complete"`
}

// TraceReport is the full mapping verification output used by `trace -all`.
type TraceReport struct {
	OK      bool          `json:"ok"`
	Status  string        `json:"status"`
	Source  *SourceCheck  `json:"source,omitempty"`
	Crop    *lineage.Crop `json:"crop"`
	Items   []TraceItem   `json:"items"`
	Summary TraceSummary  `json:"summary"`
	Reason  string        `json:"reason,omitempty"`
}

func collectKeyRows(ctx context.Context, a *archive.Archive) (map[model.Key]Row, archive.Result, error) {
	rows := make(map[model.Key]Row, 256)
	opts := archive.DefaultOptions()
	opts.Physical = true
	result, err := a.Visit(ctx, opts, func(s archive.Segment) error {
		for _, p := range s.Points {
			rows[p.Key()] = NewRow(p)
		}
		return nil
	})
	return rows, result, err
}

// TraceAll independently physically reads both archives and checks every
// lineage record against the live points and positions.
func TraceAll(ctx context.Context, derived, source *archive.Archive, doc *lineage.Document) TraceReport {
	report := TraceReport{OK: true, Status: StatusAllVerified, Crop: &doc.Crop, Items: make([]TraceItem, 0, len(doc.Records))}
	if source != nil {
		check := VerifySource(ctx, doc, source)
		report.Source = &check
		report.Summary.SourceCheck = &check
		if !check.Accepted {
			report.OK = false
			report.Status = StatusSourceMismatch
			report.Reason = check.Detail
			return report
		}
	}
	newRows, newScan, err := collectKeyRows(ctx, derived)
	if err != nil {
		report.OK = false
		report.Status = StatusVerifyFailed
		report.Reason = err.Error()
		return report
	}
	var oldRows map[model.Key]Row
	var oldScan archive.Result
	if source != nil {
		oldRows, oldScan, err = collectKeyRows(ctx, source)
		if err != nil {
			report.OK = false
			report.Status = StatusVerifyFailed
			report.Reason = err.Error()
			return report
		}
		report.Summary.SourceComplete = oldScan.Complete
	}
	report.Summary.Records = len(doc.Records)
	report.Summary.NewSideRead = len(newRows)
	report.Summary.OldSideRead = len(oldRows)

	for i := range doc.Records {
		rec := doc.Records[i]
		item := TraceItem{Record: &rec}
		status := StatusMatched
		var liveNew, liveOld *Row
		if row, ok := newRows[rec.Key()]; ok {
			liveNew = &row
			item.New = liveNew
		} else {
			status = StatusVerifyFailed
			item.Reason = "derived archive does not contain the mapped identity"
		}
		if source != nil {
			if row, ok := oldRows[rec.Key()]; ok {
				liveOld = &row
				item.Old = liveOld
			} else if status == StatusMatched {
				status = StatusVerifyFailed
				item.Reason = "source archive does not contain the mapped identity"
			}
		} else {
			liveOld = recordRow(&rec, rec.Old)
			item.Old = liveOld
		}
		checks := compareWitness(liveNew, liveOld, &rec)
		item.Checks = checks
		if status == StatusMatched && !checks.All {
			status = StatusVerifyFailed
			item.Reason = "field or position correspondence check failed"
		}
		item.Status = status
		report.Items = append(report.Items, item)
		if status == StatusMatched {
			report.Summary.Verified++
		} else {
			report.Summary.Failed++
			report.OK = false
			report.Status = StatusAllVerifyFailed
		}
	}
	if !newScan.Complete || (source != nil && !oldScan.Complete) {
		report.OK = false
		if report.Status == StatusAllVerified {
			report.Status = StatusAllVerifyFailed
		}
		report.Reason = "one or more physical scans were incomplete"
	}
	return report
}
