package codec

import (
	"encoding/binary"

	"quillspan/internal/model"
)

const (
	timeRaw byte = iota
	timeDelta
	timeStride
	timePredict
	timeRuns
)

func timeName(method byte) string {
	switch method {
	case timeRaw:
		return "absolute"
	case timeDelta:
		return "delta"
	case timeStride:
		return "stride"
	case timePredict:
		return "delta-xor"
	case timeRuns:
		return "delta-runs"
	default:
		return "unknown"
	}
}

func encodeTimes(samples []model.Sample, policy Policy) lane {
	raw := lane{method: timeRaw, data: make([]byte, 0, (len(samples)-1)*8)}
	deltas := make([]uint64, 0, len(samples)-1)
	for i := 1; i < len(samples); i++ {
		raw.data = binary.LittleEndian.AppendUint64(raw.data, uint64(samples[i].Tick))
		deltas = append(deltas, model.Span(samples[i-1].Tick, samples[i].Tick))
	}
	if policy == Raw || len(deltas) == 0 {
		return raw
	}
	difference := lane{method: timeDelta}
	stride := true
	for _, delta := range deltas {
		difference.data = binary.AppendUvarint(difference.data, delta)
		stride = stride && delta == deltas[0]
	}
	if stride {
		return shorter(raw, lane{method: timeStride, data: binary.AppendUvarint(nil, deltas[0])})
	}
	best := shorter(raw, difference)
	if policy == Fast {
		return best
	}
	predict := lane{method: timePredict}
	previous := uint64(0)
	for _, delta := range deltas {
		predict.data = binary.AppendUvarint(predict.data, delta^previous)
		previous = delta
	}
	runs := lane{method: timeRuns}
	for first := 0; first < len(deltas); {
		last := first + 1
		for last < len(deltas) && deltas[last] == deltas[first] {
			last++
		}
		runs.data = binary.AppendUvarint(runs.data, uint64(last-first))
		runs.data = binary.AppendUvarint(runs.data, deltas[first])
		first = last
	}
	return shorter(shorter(best, predict), runs)
}

func shorter(first, second lane) lane {
	if len(second.data) < len(first.data) {
		return second
	}
	return first
}

func decodeTimes(samples []model.Sample, data []byte, method byte, summary Summary) error {
	samples[0].Tick = summary.Ticks.First
	cursor := bytesCursor{data: data, lane: "time"}
	last := samples[0].Tick
	write := func(row int, delta uint64) error {
		tick, ok := model.AddTick(last, delta)
		if !ok {
			return fail("time", row, cursor.at, "tick arithmetic overflow")
		}
		if tick > summary.Ticks.Last {
			return fail("time", row, cursor.at, "tick past declared end")
		}
		last = tick
		samples[row].Tick = tick
		return nil
	}
	switch method {
	case timeRaw:
		if len(data) != (len(samples)-1)*8 {
			return fail("time", -1, 0, "absolute lane has wrong length")
		}
		for i := 1; i < len(samples); i++ {
			tick := int64(binary.LittleEndian.Uint64(data[cursor.at:]))
			if tick < last || tick > summary.Ticks.Last {
				return fail("time", i, cursor.at, "absolute tick out of bounds")
			}
			last = tick
			samples[i].Tick = tick
			cursor.at += 8
		}
	case timeStride:
		if len(samples) == 1 {
			return fail("time", 0, 0, "stride requires two or more samples")
		}
		delta, err := cursor.uvar(1)
		if err != nil {
			return err
		}
		for i := 1; i < len(samples); i++ {
			if err := write(i, delta); err != nil {
				return err
			}
		}
	case timeDelta, timePredict:
		previous := uint64(0)
		for i := 1; i < len(samples); i++ {
			value, err := cursor.uvar(i)
			if err != nil {
				return err
			}
			if method == timePredict {
				value ^= previous
				previous = value
			}
			if err := write(i, value); err != nil {
				return err
			}
		}
	case timeRuns:
		for i := 1; i < len(samples); {
			count, err := cursor.uvar(i)
			if err != nil {
				return err
			}
			if count == 0 || count > uint64(len(samples)-i) {
				return fail("time", i, cursor.at, "delta run exceeds remaining rows")
			}
			delta, err := cursor.uvar(i)
			if err != nil {
				return err
			}
			for stop := i + int(count); i < stop; i++ {
				if err := write(i, delta); err != nil {
					return err
				}
			}
		}
	default:
		return fail("time", -1, 0, "unknown time encoding")
	}
	if last != summary.Ticks.Last {
		return fail("time", len(samples)-1, cursor.at, "last tick differs from declared end")
	}
	return cursor.done()
}
