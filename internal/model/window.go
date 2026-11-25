package model

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
)

type Window struct {
	First int64
	Last  int64
}

func AllTime() Window {
	return Window{First: math.MinInt64, Last: math.MaxInt64}
}

func (w Window) Validate() error {
	if w.First > w.Last {
		return fmt.Errorf("window begins at %d after its end %d", w.First, w.Last)
	}
	return nil
}

func (w Window) Contains(time int64) bool {
	return w.First <= time && time <= w.Last
}

func (w Window) Intersects(other Window) bool {
	return w.First <= other.Last && other.First <= w.Last
}

func (w Window) Union(other Window) Window {
	return Window{First: min(w.First, other.First), Last: max(w.Last, other.Last)}
}

func (w Window) Intersect(other Window) (Window, bool) {
	narrow := Window{First: max(w.First, other.First), Last: min(w.Last, other.Last)}
	return narrow, narrow.First <= narrow.Last
}

func (w Window) Distance(time int64) uint64 {
	if time < w.First {
		return Span(time, w.First)
	}
	if time > w.Last {
		return Span(w.Last, time)
	}
	return 0
}

type Filter struct {
	Window   Window
	Clocks   map[uint32]struct{}
	Ordinals *OrdinalRange
}

type OrdinalRange struct {
	First uint64
	Last  uint64
}

func (r OrdinalRange) Contains(ordinal uint64) bool {
	return r.First <= ordinal && ordinal <= r.Last
}

func (r OrdinalRange) Intersects(other OrdinalRange) bool {
	return r.First <= other.Last && other.First <= r.Last
}

func (f Filter) Validate(cat Catalog) error {
	if err := f.Window.Validate(); err != nil {
		return err
	}
	if f.Ordinals != nil && f.Ordinals.First > f.Ordinals.Last {
		return errors.New("ordinal range begins after its end")
	}
	ids := slices.Sorted(maps.Keys(f.Clocks))
	for _, id := range ids {
		if _, ok := cat.ByID(id); !ok {
			return fmt.Errorf("unknown clock %d", id)
		}
	}
	return nil
}

func (f Filter) AcceptClock(id uint32) bool {
	if len(f.Clocks) == 0 {
		return true
	}
	_, ok := f.Clocks[id]
	return ok
}

func (f Filter) Match(p Point) bool {
	return f.AcceptClock(p.Clock) && f.Window.Contains(p.Time) &&
		(f.Ordinals == nil || f.Ordinals.Contains(p.Ordinal))
}
