package codec

import (
	"encoding/binary"

	"quillspan/internal/model"
)

const (
	ordinalRaw byte = iota
	ordinalGap
	ordinalStride
)

func ordinalName(method byte) string {
	switch method {
	case ordinalRaw:
		return "absolute"
	case ordinalGap:
		return "gap"
	case ordinalStride:
		return "stride"
	default:
		return "unknown"
	}
}

func encodeOrdinals(samples []model.Sample, policy Policy) lane {
	raw := lane{method: ordinalRaw, data: make([]byte, 0, (len(samples)-1)*8)}
	if len(samples) < 2 {
		return raw
	}
	gaps := lane{method: ordinalGap}
	firstGap := samples[1].Ordinal - samples[0].Ordinal
	same := true
	for i := 1; i < len(samples); i++ {
		value := samples[i].Ordinal
		delta := value - samples[i-1].Ordinal
		same = same && delta == firstGap
		gaps.data = binary.AppendUvarint(gaps.data, delta)
		raw.data = binary.LittleEndian.AppendUint64(raw.data, value)
	}
	if policy == Raw {
		return raw
	}
	if same {
		return shorter(raw, lane{method: ordinalStride, data: binary.AppendUvarint(nil, firstGap)})
	}
	return shorter(raw, gaps)
}

func decodeOrdinals(samples []model.Sample, data []byte, method byte, summary Summary) error {
	cursor := bytesCursor{lane: "ordinal", data: data}
	previous := summary.Ordinals.First
	samples[0].Ordinal = previous
	stride := uint64(0)
	switch method {
	case ordinalRaw:
		if len(data) != (len(samples)-1)*8 {
			return fail("ordinal", -1, 0, "absolute ordinals have wrong length")
		}
	case ordinalStride:
		if len(samples) == 1 {
			return fail("ordinal", 0, 0, "stride requires two or more samples")
		}
		var err error
		stride, err = cursor.uvar(1)
		if err != nil {
			return err
		}
	case ordinalGap:
	default:
		return fail("ordinal", -1, 0, "unknown ordinal encoding")
	}
	for i := 1; i < len(samples); i++ {
		delta := stride
		if method == ordinalGap {
			var err error
			delta, err = cursor.uvar(i)
			if err != nil {
				return err
			}
		}
		if method == ordinalRaw {
			absolute := binary.LittleEndian.Uint64(data[cursor.at:])
			cursor.at += 8
			if absolute <= previous {
				return fail("ordinal", i, cursor.at-8, "absolute ordinals do not increase")
			}
			delta = absolute - previous
		}
		next, ok := checkedOrdinal(previous, delta)
		if !ok || next > summary.Ordinals.Last {
			return fail("ordinal", i, cursor.at, "ordinal step exceeds bounds or does not increase")
		}
		samples[i].Ordinal = next
		previous = next
	}
	if previous != summary.Ordinals.Last {
		return fail("ordinal", len(samples)-1, cursor.at, "last ordinal differs from declared end")
	}
	return cursor.done()
}
