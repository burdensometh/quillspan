package codec

import "encoding/binary"

type bitWriter struct {
	data []byte
	used int
}

func newBitWriter(first uint64) bitWriter {
	return bitWriter{data: binary.LittleEndian.AppendUint64(nil, first), used: 64}
}

func (w *bitWriter) append(value uint64, width int) {
	for width > 0 {
		position := w.used % 8
		if position == 0 {
			w.data = append(w.data, 0)
		}
		take := min(width, 8-position)
		shift := width - take
		part := byte(value>>shift) & byte((1<<take)-1)
		w.data[len(w.data)-1] |= part << (8 - position - take)
		w.used += take
		width -= take
	}
}

type bitReader struct {
	data []byte
	at   int
}

func (r *bitReader) read(width, row int) (uint64, error) {
	if width > len(r.data)*8-r.at {
		return 0, fail("value", row, r.at/8, "truncated xor window")
	}
	value := uint64(0)
	for width > 0 {
		position := r.at % 8
		take := min(width, 8-position)
		part := (r.data[r.at/8] >> (8 - position - take)) & byte((1<<take)-1)
		value = value<<take | uint64(part)
		r.at += take
		width -= take
	}
	return value, nil
}

func (r *bitReader) done() error {
	right := len(r.data)*8 - r.at
	if right >= 8 {
		return fail("value", -1, r.at/8, "whole bytes after xor bitstream")
	}
	if right != 0 && r.data[len(r.data)-1]&byte((1<<right)-1) != 0 {
		return fail("value", -1, r.at/8, "xor bitstream padding is nonzero")
	}
	return nil
}
