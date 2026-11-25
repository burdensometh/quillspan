package codec

import (
	"encoding/binary"
	"math/bits"

	"quillspan/internal/model"
)

const (
	valueRaw byte = iota
	valueRepeat
	valueXORVar
	valueXORWindow
)

func valueName(method byte) string {
	switch method {
	case valueRaw:
		return "raw-bits"
	case valueRepeat:
		return "repeat-bits"
	case valueXORVar:
		return "xor-varint"
	case valueXORWindow:
		return "xor-window"
	default:
		return "unknown"
	}
}

func encodeValues(samples []model.Sample, policy Policy) lane {
	raw := lane{method: valueRaw, data: make([]byte, 0, len(samples)*8)}
	for _, s := range samples {
		raw.data = binary.LittleEndian.AppendUint64(raw.data, s.Bits)
	}
	if policy == Raw || len(samples) < 2 {
		return raw
	}
	first := samples[0].Bits
	previous := first
	allSame := true
	vars := lane{method: valueXORVar, data: binary.LittleEndian.AppendUint64(nil, first)}
	for _, s := range samples[1:] {
		delta := s.Bits ^ previous
		allSame = allSame && delta == 0
		vars.data = binary.AppendUvarint(vars.data, delta)
		previous = s.Bits
	}
	if allSame {
		return lane{method: valueRepeat, data: binary.LittleEndian.AppendUint64(nil, first)}
	}
	best := shorter(raw, vars)
	if policy == Fast {
		return best
	}
	bitsLane := newBitWriter(first)
	previous = first
	var window xorWindow
	for _, s := range samples[1:] {
		delta := s.Bits ^ previous
		previous = s.Bits
		if delta == 0 {
			bitsLane.append(0, 1)
			continue
		}
		bitsLane.append(1, 1)
		lead := bits.LeadingZeros64(delta)
		trail := bits.TrailingZeros64(delta)
		currentWidth := 64 - lead - trail
		if window.width != 0 && lead >= window.lead && trail >= window.trail &&
			window.width <= currentWidth+12 {
			bitsLane.append(0, 1)
		} else {
			bitsLane.append(1, 1)
			bitsLane.append(uint64(lead), 6)
			bitsLane.append(uint64(currentWidth-1), 6)
			window = xorWindow{lead: lead, trail: trail, width: currentWidth}
		}
		bitsLane.append(delta>>window.trail, window.width)
	}
	return shorter(best, lane{method: valueXORWindow, data: bitsLane.data})
}

type xorWindow struct {
	lead  int
	trail int
	width int
}

func decodeValues(samples []model.Sample, data []byte, method byte, _ Summary) error {
	if len(data) < 8 {
		return fail("value", 0, 0, "initial float representation is missing")
	}
	previous := binary.LittleEndian.Uint64(data)
	samples[0].Bits = previous
	switch method {
	case valueRaw:
		if len(data) != len(samples)*8 {
			return fail("value", -1, 0, "raw representations have wrong length")
		}
		for i := range samples[1:] {
			samples[i+1].Bits = binary.LittleEndian.Uint64(data[(i+1)*8:])
		}
	case valueRepeat:
		if len(data) != 8 {
			return fail("value", -1, 8, "bytes after repeated representation")
		}
		for i := range samples[1:] {
			samples[i+1].Bits = previous
		}
	case valueXORVar:
		cursor := bytesCursor{data: data, at: 8, lane: "value"}
		for i := 1; i < len(samples); i++ {
			delta, err := cursor.uvar(i)
			if err != nil {
				return err
			}
			previous ^= delta
			samples[i].Bits = previous
		}
		return cursor.done()
	case valueXORWindow:
		return decodeWindows(samples, data, previous)
	default:
		return fail("value", -1, 0, "unknown value encoding")
	}
	return nil
}

func decodeWindows(samples []model.Sample, data []byte, previous uint64) error {
	reader := bitReader{data: data, at: 64}
	var window xorWindow
	for i := 1; i < len(samples); i++ {
		change, err := reader.read(1, i)
		if err != nil {
			return err
		}
		if change == 1 {
			redefine, err := reader.read(1, i)
			if err != nil {
				return err
			}
			if redefine == 1 {
				lead, err := reader.read(6, i)
				if err != nil {
					return err
				}
				width, err := reader.read(6, i)
				if err != nil {
					return err
				}
				if lead+width+1 > 64 {
					return fail("value", i, reader.at/8, "xor window exceeds 64 bits")
				}
				window = xorWindow{lead: int(lead), width: int(width) + 1, trail: 63 - int(lead) - int(width)}
			}
			if window.width == 0 {
				return fail("value", i, reader.at/8, "xor window reused before definition")
			}
			value, err := reader.read(window.width, i)
			if err != nil {
				return err
			}
			if value == 0 || (redefine == 1 && (value&1 == 0 || bits.Len64(value) != window.width)) {
				return fail("value", i, reader.at/8, "xor window representation is not canonical")
			}
			previous ^= value << window.trail
		}
		samples[i].Bits = previous
	}
	return reader.done()
}
