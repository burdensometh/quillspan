package framing

import (
	"bytes"
	"context"
	"errors"
)

const (
	DefaultScanBytes   = 2 << 20
	MaxScanBytes       = 16 << 20
	scanChunk          = 32 << 10
	maxSignatureChecks = 2048
)

var ErrScanLimit = errors.New("resynchronization limit exhausted")

// FindFrame scans a bounded byte range for the next CRC-valid frame envelope.
// Callers decide whether its role and sequence are consistent with their stream.
func (s *Session) FindFrame(start, end, limit int64, accept func(int64, FrameHeader) (bool, error)) (int64, FrameHeader, error) {
	if start < 0 || end < start || end > s.source.size || limit <= 0 || limit > MaxScanBytes {
		return 0, FrameHeader{}, ErrScanLimit
	}
	stop := start + min(limit, end-start)
	overlap := len(frameMagic) - 1
	buf := make([]byte, scanChunk+overlap)
	checks := 0
	carried := 0
	for at := start; at < stop; {
		read := min(int64(scanChunk), stop-at)
		length := carried + int(read)
		if err := s.ReadAt(buf[carried:length], at); err != nil {
			return 0, FrameHeader{}, err
		}
		s.work.ScanBytes += uint64(read)
		for from := 0; from < length; {
			match := bytes.Index(buf[from:length], frameMagic[:])
			if match < 0 {
				break
			}
			index := from + match
			from = index + 1
			checks++
			if checks > maxSignatureChecks {
				return 0, FrameHeader{}, ErrScanLimit
			}
			address := at - int64(carried) + int64(index)
			h, err := s.ReadFrameHeader(address, end)
			if terminal(err) {
				return 0, FrameHeader{}, err
			}
			if err == nil {
				ok, err := accept(address, h)
				if err != nil {
					return 0, FrameHeader{}, err
				}
				if ok {
					return address, h, nil
				}
			}
		}
		carried = min(overlap, length)
		copy(buf[:carried], buf[length-carried:length])
		at += read
	}
	return 0, FrameHeader{}, ErrScanLimit
}

func terminal(err error) bool {
	return errors.Is(err, ErrBudget) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
