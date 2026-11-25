package codec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"quillspan/internal/model"
)

const (
	PrefixBytes = 56
	MaxSamples  = 4096
	MaxBytes    = PrefixBytes + MaxSamples*32
)

type Policy string

const (
	Balanced Policy = "balanced"
	Fast     Policy = "fast"
	Raw      Policy = "raw"
)

func (p Policy) Validate() error {
	switch p {
	case Balanced, Fast, Raw:
		return nil
	default:
		return fmt.Errorf("unknown compression policy %q", p)
	}
}

type Summary struct {
	Clock    uint32
	Count    uint32
	Ticks    model.Window
	Ordinals model.OrdinalRange
}

func (s Summary) Times(clock model.Clock) (model.Window, error) {
	if clock.ID != s.Clock {
		return model.Window{}, errors.New("clock id differs from segment")
	}
	first, err := clock.Project(s.Ticks.First)
	if err != nil {
		return model.Window{}, err
	}
	last, err := clock.Project(s.Ticks.Last)
	if err != nil {
		return model.Window{}, err
	}
	return model.Window{First: first, Last: last}, nil
}

func (s Summary) Validate() error {
	if s.Clock == 0 || s.Count == 0 || s.Count > MaxSamples {
		return errors.New("invalid segment clock or count")
	}
	if err := s.Ticks.Validate(); err != nil {
		return err
	}
	if s.Ordinals.First > s.Ordinals.Last || s.Ordinals.Last-s.Ordinals.First < uint64(s.Count-1) {
		return errors.New("ordinal bounds cannot contain declared samples")
	}
	if s.Count == 1 && (s.Ordinals.First != s.Ordinals.Last || s.Ticks.First != s.Ticks.Last) {
		return errors.New("singleton bounds disagree")
	}
	return nil
}

type Layout struct {
	Summary Summary
	Widths  [3]uint32
	Methods [3]byte
}

var laneNames = [3]string{"time", "ordinal", "value"}

func (l Layout) Names() [3]string {
	return [3]string{timeName(l.Methods[0]), ordinalName(l.Methods[1]), valueName(l.Methods[2])}
}

func (l Layout) LaneStart(lane int) int {
	at := PrefixBytes
	for _, size := range l.Widths[:lane] {
		at += int(size)
	}
	return at
}

type DecodeError struct {
	Lane string
	Row  int
	Byte int
	Err  error
}

func (e *DecodeError) Error() string {
	if e.Row < 0 {
		return fmt.Sprintf("%s byte %d: %v", e.Lane, e.Byte, e.Err)
	}
	return fmt.Sprintf("%s row %d byte %d: %v", e.Lane, e.Row, e.Byte, e.Err)
}

func (e *DecodeError) Unwrap() error {
	return e.Err
}

func fail(lane string, row, pos int, msg string) error {
	return &DecodeError{Lane: lane, Row: row, Byte: pos, Err: errors.New(msg)}
}

func Inspect(body []byte) (Layout, error) {
	if len(body) < PrefixBytes || len(body) > MaxBytes {
		return Layout{}, fail("prefix", -1, 0, "invalid segment size")
	}
	payload := binary.LittleEndian
	l := Layout{
		Summary: Summary{
			Clock:    payload.Uint32(body),
			Count:    payload.Uint32(body[4:]),
			Ticks:    model.Window{First: int64(payload.Uint64(body[8:])), Last: int64(payload.Uint64(body[16:]))},
			Ordinals: model.OrdinalRange{First: payload.Uint64(body[24:]), Last: payload.Uint64(body[32:])},
		},
		Widths:  [3]uint32{payload.Uint32(body[40:]), payload.Uint32(body[44:]), payload.Uint32(body[48:])},
		Methods: [3]byte{body[52], body[53], body[54]},
	}
	if body[55] != 0 {
		return Layout{}, fail("prefix", -1, 55, "reserved byte is nonzero")
	}
	if err := l.Summary.Validate(); err != nil {
		return Layout{}, &DecodeError{Lane: "prefix", Row: -1, Byte: 0, Err: err}
	}
	left := len(body) - PrefixBytes
	for j, width := range l.Widths {
		if uint64(width) > uint64(left) {
			return Layout{}, fail(laneNames[j], -1, 40+j*4, "lane exceeds segment payload")
		}
		left -= int(width)
	}
	if left != 0 {
		return Layout{}, fail("prefix", -1, len(body)-left, "bytes after final lane")
	}
	return l, nil
}

type lane struct {
	method byte
	data   []byte
}

func Encode(samples []model.Sample, policy Policy) ([]byte, Layout, error) {
	if err := policy.Validate(); err != nil {
		return nil, Layout{}, err
	}
	if len(samples) == 0 || len(samples) > MaxSamples {
		return nil, Layout{}, fmt.Errorf("segment requires 1 to %d samples", MaxSamples)
	}
	first, last := samples[0], samples[len(samples)-1]
	summary := Summary{
		Clock: first.Clock, Count: uint32(len(samples)),
		Ticks:    model.Window{First: first.Tick, Last: last.Tick},
		Ordinals: model.OrdinalRange{First: first.Ordinal, Last: last.Ordinal},
	}
	if err := summary.Validate(); err != nil {
		return nil, Layout{}, err
	}
	for i := 1; i < len(samples); i++ {
		if err := model.CheckNext(samples[i-1], samples[i]); err != nil {
			return nil, Layout{}, fmt.Errorf("row %d: %w", i, err)
		}
	}
	lanes := [3]lane{encodeTimes(samples, policy), encodeOrdinals(samples, policy), encodeValues(samples, policy)}
	body := make([]byte, PrefixBytes, PrefixBytes+len(lanes[0].data)+len(lanes[1].data)+len(lanes[2].data))
	payload := binary.LittleEndian
	payload.PutUint32(body, summary.Clock)
	payload.PutUint32(body[4:], summary.Count)
	payload.PutUint64(body[8:], uint64(summary.Ticks.First))
	payload.PutUint64(body[16:], uint64(summary.Ticks.Last))
	payload.PutUint64(body[24:], summary.Ordinals.First)
	payload.PutUint64(body[32:], summary.Ordinals.Last)
	layout := Layout{Summary: summary}
	for j, column := range lanes {
		layout.Widths[j] = uint32(len(column.data))
		layout.Methods[j] = column.method
		payload.PutUint32(body[40+j*4:], layout.Widths[j])
		body[52+j] = column.method
		body = append(body, column.data...)
	}
	return body, layout, nil
}

func Decode(body []byte) ([]model.Sample, Layout, error) {
	layout, err := Inspect(body)
	if err != nil {
		return nil, Layout{}, err
	}
	samples := make([]model.Sample, layout.Summary.Count)
	for i := range samples {
		samples[i].Clock = layout.Summary.Clock
	}
	decoders := [3]func([]model.Sample, []byte, byte, Summary) error{
		decodeTimes, decodeOrdinals, decodeValues,
	}
	for j, decode := range decoders {
		start := layout.LaneStart(j)
		if err := decode(samples, body[start:start+int(layout.Widths[j])], layout.Methods[j], layout.Summary); err != nil {
			var detailed *DecodeError
			if errors.As(err, &detailed) {
				detailed.Byte += start
			}
			return nil, layout, err
		}
	}
	return samples, layout, nil
}

type bytesCursor struct {
	data []byte
	at   int
	lane string
}

func (c *bytesCursor) uvar(row int) (uint64, error) {
	n, width := binary.Uvarint(c.data[c.at:])
	if width <= 0 {
		return 0, fail(c.lane, row, c.at, "truncated or overflowing unsigned varint")
	}
	if width > 1 && c.data[c.at+width-1] == 0 {
		return 0, fail(c.lane, row, c.at, "noncanonical unsigned varint")
	}
	c.at += width
	return n, nil
}

func (c *bytesCursor) done() error {
	if c.at != len(c.data) {
		return fail(c.lane, -1, c.at, "unconsumed lane bytes")
	}
	return nil
}

func checkedOrdinal(previous, delta uint64) (uint64, bool) {
	if delta == 0 || math.MaxUint64-previous < delta {
		return 0, false
	}
	return previous + delta, true
}
