package archive

import (
	"context"
	"errors"
	"fmt"

	"quillspan/internal/framing"
	"quillspan/internal/model"
)

type AddressResult struct {
	Segment *Segment
	Work    framing.Metrics
	Issue   *Issue
}

func (a *Archive) SegmentAt(ctx context.Context, offset int64, readLimit uint64) (AddressResult, error) {
	session := a.source.Session(ctx, readLimit)
	end := a.source.Size()
	if a.footerOK {
		end = a.footer.DataEnd
	}
	if offset < a.head.DataStart() || offset >= end {
		return AddressResult{}, errors.New("physical offset outside sample extent")
	}
	header, err := session.ReadFrameHeader(offset, end)
	if err == nil && (header.Kind != framing.RoleData || header.ID > framing.MaxSegments) {
		err = fmt.Errorf("physical offset has %s envelope with id %d", framing.RoleName(header.Kind), header.ID)
	}
	var segment Segment
	if err == nil {
		segment, _, err = a.readSegment(session, offset, header)
	}
	result := AddressResult{Work: session.Metrics()}
	if err != nil {
		if isStop(err) {
			return result, err
		}
		issue := newIssue(offset, header.ID, "position", err, true)
		if header.Bytes != 0 {
			issue.End = offset + header.Total()
		}
		result.Issue = &issue
		return result, nil
	}
	result.Segment = &segment
	return result, nil
}

func (s Segment) PointAt(row uint32) (model.Point, error) {
	if s.Entry.Samples <= row {
		return model.Point{}, fmt.Errorf("row %d outside segment of %d rows", row, s.Entry.Samples)
	}
	for _, point := range s.Points {
		if point.Source.Row == row {
			return point, nil
		}
	}
	return model.Point{}, fmt.Errorf("row %d not retained in selection", row)
}
