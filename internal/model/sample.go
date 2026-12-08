package model

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

type Sample struct {
	Clock   uint32
	Ordinal uint64
	Tick    int64
	Bits    uint64
}

func (s Sample) Key() Key {
	return Key{Clock: s.Clock, Ordinal: s.Ordinal}
}

type Key struct {
	Clock   uint32
	Ordinal uint64
}

func (k Key) String() string {
	return fmt.Sprintf("%d:%d", k.Clock, k.Ordinal)
}

func CompareKey(a, b Key) int {
	if same := cmp.Compare(a.Clock, b.Clock); same != 0 {
		return same
	}
	return cmp.Compare(a.Ordinal, b.Ordinal)
}

func CheckNext(previous, next Sample) error {
	if previous.Clock != next.Clock {
		return errors.New("sample belongs to a different clock")
	}
	if next.Ordinal <= previous.Ordinal {
		return fmt.Errorf("ordinal %d does not follow %d", next.Ordinal, previous.Ordinal)
	}
	if next.Tick < previous.Tick {
		return fmt.Errorf("tick %d precedes %d", next.Tick, previous.Tick)
	}
	return nil
}

type Position struct {
	Offset  int64  `json:"offset"`
	Segment uint64 `json:"segment"`
	Row     uint32 `json:"row"`
}

type Point struct {
	Sample
	// Time is the projected common nanosecond instant when TimeValid is true.
	// When TimeValid is false the projection Origin+Tick*Step is not
	// representable as int64 and Time holds the canonical zero value; the
	// point is still stored and recoverable by clock and ordinal.
	Time      int64
	TimeValid bool
	Source    Position
}

// ComparePoint orders by projected time, then clock and ordinal, then physical
// position. Points without a usable common time sort after every timed point;
// their identity and physical position still give a total order.
func ComparePoint(a, b Point) int {
	switch {
	case a.TimeValid && !b.TimeValid:
		return -1
	case !a.TimeValid && b.TimeValid:
		return 1
	case a.TimeValid && b.TimeValid:
		if ordered := cmp.Compare(a.Time, b.Time); ordered != 0 {
			return ordered
		}
	}
	if ordered := CompareKey(a.Key(), b.Key()); ordered != 0 {
		return ordered
	}
	if ordered := cmp.Compare(a.Source.Offset, b.Source.Offset); ordered != 0 {
		return ordered
	}
	return cmp.Compare(a.Source.Row, b.Source.Row)
}

func CompareLocation(a, b Point) int {
	if ordered := cmp.Compare(a.Source.Offset, b.Source.Offset); ordered != 0 {
		return ordered
	}
	return cmp.Compare(a.Source.Row, b.Source.Row)
}

func HexBits(value uint64) string {
	return fmt.Sprintf("%016x", value)
}

func ParseBits(s string) (uint64, error) {
	s = strings.TrimPrefix(s, "0x")
	if len(s) != 16 || strings.IndexFunc(s, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
	}) >= 0 {
		return 0, errors.New("float representation requires exactly 16 hexadecimal digits")
	}
	return strconv.ParseUint(s, 16, 64)
}

const (
	signBit      uint64 = 1 << 63
	expBits      uint64 = 0x7ff0000000000000
	fractionBits uint64 = 0x000fffffffffffff
)

type FloatClass string

const (
	PositiveZero FloatClass = "positive-zero"
	NegativeZero FloatClass = "negative-zero"
	PositiveInf  FloatClass = "positive-infinity"
	NegativeInf  FloatClass = "negative-infinity"
	QuietNaN     FloatClass = "quiet-nan"
	SignalingNaN FloatClass = "signaling-nan"
	Subnormal    FloatClass = "subnormal"
	Normal       FloatClass = "normal"
)

func Classify(value uint64) FloatClass {
	negative := value&signBit != 0
	switch value & expBits {
	case 0:
		if value&fractionBits != 0 {
			return Subnormal
		}
		if negative {
			return NegativeZero
		}
		return PositiveZero
	case expBits:
		fraction := value & fractionBits
		switch {
		case fraction == 0 && negative:
			return NegativeInf
		case fraction == 0:
			return PositiveInf
		case fraction&(1<<51) != 0:
			return QuietNaN
		default:
			return SignalingNaN
		}
	default:
		return Normal
	}
}

func IsNaN(value uint64) bool {
	return value&expBits == expBits && value&fractionBits != 0
}

// OrderedValue compares numeric representatives for envelope operations.
// Its ordering distinguishes -0 from +0; callers handle NaNs separately.
func OrderedValue(value uint64) uint64 {
	if value&signBit != 0 {
		return ^value
	}
	return value | signBit
}

func AddTick(tick int64, delta uint64) (int64, bool) {
	room := uint64(math.MaxInt64) - uint64(tick)
	if delta > room {
		return 0, false
	}
	return int64(uint64(tick) + delta), true
}

func Span(lo, hi int64) uint64 {
	return uint64(hi) - uint64(lo)
}
