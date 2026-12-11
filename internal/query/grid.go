package query

import (
	"cmp"
	"errors"
	"math"
	"slices"
)

// The envelope lattice is defined by one fixed time origin and a positive
// width. Every window of a split statistics run must use the same Grid so
// that buckets which straddle a window seam carry the same stable identity.
//
// Time arithmetic stays inside the signed int64 projection domain used by the
// rest of QuillSpan. To make interval geometry overflow-free, signed instants
// are mapped to unsigned ranks with the sign bit flipped; this bijection
// preserves chronological order over the whole int64 range and distances are
// ordinary uint64 subtraction.

const timeSignBit uint64 = 1 << 63

func timeRank(t int64) uint64 { return uint64(t) ^ timeSignBit }

func rankTime(r uint64) int64 { return int64(r ^ timeSignBit) }

const maxRank = ^uint64(0)

// Grid is a fixed-width bucket lattice anchored at Origin in shared
// projected nanoseconds. Bucket n covers the inclusive instants
// [Origin+n*Width, Origin+(n+1)*Width-1].
type Grid struct {
	Origin int64  `json:"origin"`
	Width  uint64 `json:"width"`
}

func (g Grid) validate() error {
	if g.Width == 0 {
		return errors.New("bucket width must be positive")
	}
	return nil
}

// coordinate locates t on the lattice. It returns the mathematical floor index
// n = floor((t-Origin)/Width) as int64 and the inclusive left boundary of the
// containing bucket. Extreme lattices whose index or boundary leaves the
// int64 domain are rejected instead of silently wrapping.
func (g Grid) coordinate(t int64) (index int64, start int64, err error) {
	if err := g.validate(); err != nil {
		return 0, 0, err
	}
	if t >= g.Origin {
		// d is the true non-negative distance Origin -> t (at most 2^64-1).
		d := uint64(t) - uint64(g.Origin)
		n := d / g.Width
		if n > uint64(math.MaxInt64) {
			return 0, 0, errors.New("bucket index cannot be represented as int64")
		}
		product := n * g.Width
		// Origin + product lies between Origin and t, hence inside int64.
		start = int64(uint64(g.Origin) + product)
		return int64(n), start, nil
	}
	// t is before the origin. d = Origin - t is a positive distance.
	d := uint64(g.Origin) - uint64(t)
	k := (d-1)/g.Width + 1 // ceil(d/Width), so the index is -k.
	if k > uint64(math.MaxInt64) {
		return 0, 0, errors.New("bucket index cannot be represented as int64")
	}
	if k > maxRank/g.Width {
		return 0, 0, errors.New("bucket boundary cannot be represented")
	}
	kw := k * g.Width
	// Origin - kw must not fall below MinInt64.
	var room uint64
	if g.Origin >= 0 {
		room = uint64(g.Origin) + timeSignBit
	} else {
		room = uint64(g.Origin - math.MinInt64)
	}
	if kw > room {
		return 0, 0, errors.New("bucket boundary cannot be represented")
	}
	start = int64(uint64(g.Origin) - kw)
	return -int64(k), start, nil
}

// rangeRanks returns the inclusive rank interval of the bucket whose left
// boundary is start. The right edge is clamped to the end of the int64 time
// domain when a nominal bucket would run past MaxInt64.
func (g Grid) rangeRanks(start int64) (lo uint64, hi uint64) {
	lo = timeRank(start)
	extent := g.Width - 1
	if extent > maxRank-lo {
		hi = maxRank
	} else {
		hi = lo + extent
	}
	return lo, hi
}

// endTime returns the inclusive last representable instant of the bucket.
func (g Grid) endTime(start int64) int64 {
	_, hi := g.rangeRanks(start)
	return rankTime(hi)
}

// rankInterval is an inclusive interval on the rank axis (one rank per int64
// instant).
type rankInterval struct {
	lo uint64
	hi uint64
}

func windowRanks(first, last int64) (rankInterval, error) {
	if first > last {
		return rankInterval{}, errors.New("window begins after its end")
	}
	return rankInterval{lo: timeRank(first), hi: timeRank(last)}, nil
}

func intervalFromRanks(r rankInterval) TimeInterval {
	return TimeInterval{Start: rankTime(r.lo), End: rankTime(r.hi)}
}

func intervalsFromRanks(in []rankInterval) []TimeInterval {
	if len(in) == 0 {
		return []TimeInterval{}
	}
	out := make([]TimeInterval, 0, len(in))
	for _, r := range in {
		out = append(out, intervalFromRanks(r))
	}
	return out
}

func intersectRanks(a, b rankInterval) (rankInterval, bool) {
	lo := max(a.lo, b.lo)
	hi := min(a.hi, b.hi)
	return rankInterval{lo: lo, hi: hi}, lo <= hi
}

// mergeRankIntervals unions inclusive rank intervals. Intervals that touch at
// adjacent instants (hi+1 == next.lo) are merged because the axis is discrete
// nanosecond instants and the union is contiguous.
func mergeRankIntervals(in []rankInterval) []rankInterval {
	if len(in) == 0 {
		return nil
	}
	sorted := append([]rankInterval(nil), in...)
	slices.SortFunc(sorted, func(a, b rankInterval) int { return cmp.Compare(a.lo, b.lo) })
	merged := []rankInterval{sorted[0]}
	for _, r := range sorted[1:] {
		last := &merged[len(merged)-1]
		adjacent := last.hi < maxRank && r.lo == last.hi+1
		if r.lo <= last.hi || adjacent {
			if r.hi > last.hi {
				last.hi = r.hi
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}
