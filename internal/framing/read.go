package framing

import (
	"context"
	"errors"
	"fmt"
	"io"
)

var ErrBudget = errors.New("read budget exhausted")

type Source struct {
	reader io.ReaderAt
	size   int64
}

func NewSource(reader io.ReaderAt, size int64) (Source, error) {
	if size < HeaderBytes || size > MaxArchive {
		return Source{}, errors.New("archive size outside supported range")
	}
	return Source{reader: reader, size: size}, nil
}

func (s Source) Size() int64 {
	return s.size
}

type Metrics struct {
	ReadCalls    uint64 `json:"read_calls"`
	ReadBytes    uint64 `json:"read_bytes"`
	FrameHeaders uint64 `json:"frame_headers"`
	DataBodies   uint64 `json:"data_bodies"`
	IndexBodies  uint64 `json:"index_bodies"`
	ScanBytes    uint64 `json:"scan_bytes"`
}

type Session struct {
	source  Source
	context context.Context
	limit   uint64
	work    Metrics
}

func (s Source) Session(ctx context.Context, limit uint64) *Session {
	return &Session{source: s, context: ctx, limit: limit}
}

func (s *Session) Metrics() Metrics {
	return s.work
}

func (s *Session) Check() error {
	return s.context.Err()
}

func (s *Session) ReadAt(dst []byte, offset int64) error {
	if err := s.Check(); err != nil {
		return err
	}
	if offset < 0 || offset > s.source.size || int64(len(dst)) > s.source.size-offset {
		return io.ErrUnexpectedEOF
	}
	if s.limit != 0 && uint64(len(dst)) > s.limit-s.work.ReadBytes {
		return ErrBudget
	}
	if len(dst) == 0 {
		return nil
	}
	n, err := s.source.reader.ReadAt(dst, offset)
	s.work.ReadCalls++
	s.work.ReadBytes += uint64(n)
	if n == len(dst) && (err == nil || errors.Is(err, io.EOF)) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

type ReadError struct {
	Offset int64
	Stage  string
	Err    error
}

func (e *ReadError) Error() string {
	return fmt.Sprintf("%s at byte %d: %v", e.Stage, e.Offset, e.Err)
}

func (e *ReadError) Unwrap() error {
	return e.Err
}

func (s *Session) Header(maxCatalog int) (Header, []byte, error) {
	var fixed [HeaderBytes]byte
	if err := s.ReadAt(fixed[:], 0); err != nil {
		return Header{}, nil, &ReadError{Offset: 0, Stage: "header", Err: err}
	}
	h, err := DecodeHeader(fixed[:], maxCatalog)
	if err != nil {
		return Header{}, nil, &ReadError{Offset: 0, Stage: "header", Err: err}
	}
	data := make([]byte, h.CatalogBytes)
	if err := s.ReadAt(data, HeaderBytes); err != nil {
		return Header{}, nil, &ReadError{Offset: HeaderBytes, Stage: "catalog", Err: err}
	}
	if Checksum(data) != h.CatalogCRC {
		return Header{}, nil, &ReadError{Offset: HeaderBytes, Stage: "catalog", Err: errors.New("checksum differs")}
	}
	return h, data, nil
}

func (s *Session) Footer(start int64, version byte) (Footer, error) {
	at := s.source.size - FooterBytes
	var bytes [FooterBytes]byte
	if err := s.ReadAt(bytes[:], at); err != nil {
		return Footer{}, &ReadError{Offset: at, Stage: "footer", Err: err}
	}
	f, err := DecodeFooter(bytes[:], s.source.size, start, version)
	if err != nil {
		return Footer{}, &ReadError{Offset: at, Stage: "footer", Err: err}
	}
	return f, nil
}

func (s *Session) ReadFrameHeader(offset, end int64) (FrameHeader, error) {
	if offset < 0 || end > s.source.size || end < offset || end-offset < FrameBytes {
		return FrameHeader{}, &ReadError{Offset: offset, Stage: "frame header", Err: io.ErrUnexpectedEOF}
	}
	var bytes [FrameBytes]byte
	if err := s.ReadAt(bytes[:], offset); err != nil {
		return FrameHeader{}, &ReadError{Offset: offset, Stage: "frame header", Err: err}
	}
	s.work.FrameHeaders++
	header, err := DecodeFrameHeader(bytes[:])
	if err != nil {
		return FrameHeader{}, &ReadError{Offset: offset, Stage: "frame header", Err: err}
	}
	if header.Total() > end-offset {
		return FrameHeader{}, &ReadError{Offset: offset, Stage: "frame extent", Err: io.ErrUnexpectedEOF}
	}
	return header, nil
}

func (s *Session) Body(offset int64, h FrameHeader, maxBytes uint32) ([]byte, error) {
	if h.Bytes == 0 || h.Bytes > maxBytes || h.Bytes > RoleBodyLimit(h.Kind) {
		return nil, &ReadError{Offset: offset, Stage: "frame limit", Err: errors.New("body outside role byte limit")}
	}
	at := offset + FrameBytes
	if offset < 0 || at < offset || at > s.source.size || int64(h.Bytes) > s.source.size-at {
		return nil, &ReadError{Offset: offset, Stage: "frame extent", Err: io.ErrUnexpectedEOF}
	}
	buf := make([]byte, h.Bytes)
	if err := s.ReadAt(buf, at); err != nil {
		return nil, &ReadError{Offset: at, Stage: "frame body", Err: err}
	}
	if h.Kind == RoleData {
		s.work.DataBodies++
	} else {
		s.work.IndexBodies++
	}
	if Checksum(buf) != h.CRC {
		return nil, &ReadError{Offset: at, Stage: "frame body", Err: errors.New("checksum differs")}
	}
	return buf, nil
}
