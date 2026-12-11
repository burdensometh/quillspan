package framing

import (
	"errors"
	"fmt"
	"io"
)

type Writer struct {
	target  io.Writer
	offset  int64
	failure error
}

func NewWriter(target io.Writer) *Writer {
	return &Writer{target: target}
}

func (w *Writer) Position() int64 {
	return w.offset
}

func (w *Writer) write(data []byte) error {
	if w.failure != nil {
		return w.failure
	}
	if int64(len(data)) > MaxArchive-w.offset {
		w.failure = errors.New("archive byte limit exceeded")
		return w.failure
	}
	n, err := w.target.Write(data)
	w.offset += int64(n)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.failure = err
	}
	return err
}

func (w *Writer) Header(version byte, catalog []byte) error {
	if w.offset != 0 || !Supports(version) || len(catalog) == 0 || len(catalog) > MaxBody {
		return errors.New("cannot emit an archive header here")
	}
	h := Header{Version: version, CatalogBytes: uint32(len(catalog)), CatalogCRC: Checksum(catalog)}
	if err := w.write(h.Encode()); err != nil {
		return err
	}
	return w.write(catalog)
}

func (w *Writer) Frame(kind byte, id uint64, body []byte) (int64, FrameHeader, error) {
	at := w.offset
	limit := RoleBodyLimit(kind)
	if at < HeaderBytes || len(body) == 0 || len(body) > int(limit) ||
		kind < RoleData || kind > RoleLineage || (kind == RoleData || kind == RoleLeaf) != (id != 0) {
		return at, FrameHeader{}, errors.New("cannot emit frame with invalid header")
	}
	h := FrameHeader{Kind: kind, ID: id, Bytes: uint32(len(body)), CRC: Checksum(body)}
	if err := w.write(h.Encode()); err != nil {
		return at, FrameHeader{}, fmt.Errorf("frame head at %d: %w", at, err)
	}
	if err := w.write(body); err != nil {
		return at, FrameHeader{}, fmt.Errorf("frame body at %d: %w", at, err)
	}
	return at, h, nil
}

func (w *Writer) Footer(f Footer) error {
	if f.ArchiveBytes != w.offset+FooterBytes {
		return errors.New("footer byte count differs from stream position")
	}
	return w.write(f.Encode())
}
