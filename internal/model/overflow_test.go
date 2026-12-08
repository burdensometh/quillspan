package model

import (
	"math"
	"testing"
)

func TestProjectSpanCountsUntimed(t *testing.T) {
	clock := Clock{ID: 1, Name: "wide", Origin: math.MaxInt64 - 807, Step: 1000}
	samples := []Sample{
		{Clock: 1, Ordinal: 10, Tick: 0}, // Origin itself is representable
		{Clock: 1, Ordinal: 11, Tick: 1}, // Origin + 1000 overflows high
		{Clock: 1, Ordinal: 12, Tick: 2},
	}
	span, timed, untimed := clock.ProjectSpan(samples)
	if timed != 1 || untimed != 2 {
		t.Fatalf("counts timed=%d untimed=%d", timed, untimed)
	}
	if span != (Window{First: math.MaxInt64 - 807, Last: math.MaxInt64 - 807}) {
		t.Fatalf("span = %+v", span)
	}

	low := Clock{ID: 2, Name: "low", Origin: math.MinInt64 + 808, Step: 1000}
	lowSamples := []Sample{
		{Clock: 2, Ordinal: 1, Tick: -1}, // Origin - 1000 underflows low
		{Clock: 2, Ordinal: 2, Tick: 0},  // Origin representable
		{Clock: 2, Ordinal: 3, Tick: 1},
	}
	lowSpan, lowTimed, lowUntimed := low.ProjectSpan(lowSamples)
	if lowTimed != 2 || lowUntimed != 1 {
		t.Fatalf("low counts timed=%d untimed=%d", lowTimed, lowUntimed)
	}
	want := Window{First: math.MinInt64 + 808, Last: math.MinInt64 + 1808}
	if lowSpan != want {
		t.Fatalf("low span = %+v want %+v", lowSpan, want)
	}
}

func TestFilterUntimedPolicy(t *testing.T) {
	timed := Point{Sample: Sample{Clock: 1, Ordinal: 1, Tick: 0}, Time: 10, TimeValid: true}
	untimed := Point{Sample: Sample{Clock: 1, Ordinal: 2, Tick: math.MaxInt64}}

	strict := Filter{Window: Window{First: 0, Last: 100}}
	if !strict.Match(timed) {
		t.Fatal("strict window should match timed point")
	}
	if strict.Match(untimed) {
		t.Fatal("strict window must exclude untimed point")
	}

	open := Filter{Window: AllTime(), AllowUntimed: true}
	if !open.Match(timed) || !open.Match(untimed) {
		t.Fatal("open filter should match every point")
	}

	ordinal := &OrdinalRange{First: 2, Last: 2}
	byOrdinal := Filter{Window: AllTime(), AllowUntimed: true, Ordinals: ordinal}
	if byOrdinal.Match(timed) || !byOrdinal.Match(untimed) {
		t.Fatal("ordinal filter should select only ordinal 2 including untimed")
	}

	clockFilter := Filter{Window: AllTime(), AllowUntimed: true, Clocks: map[uint32]struct{}{2: {}}}
	if clockFilter.Match(timed) || clockFilter.Match(untimed) {
		t.Fatal("clock filter should exclude clock 1")
	}
}

func TestComparePointPlacesUntimedLast(t *testing.T) {
	a := Point{Sample: Sample{Clock: 1, Ordinal: 9}, Time: 0, TimeValid: true}
	b := Point{Sample: Sample{Clock: 1, Ordinal: 1}, Time: 0, TimeValid: true}
	if ComparePoint(a, b) <= 0 {
		t.Fatal("same-time points order by ordinal")
	}
	untimed := Point{Sample: Sample{Clock: 1, Ordinal: 0}, Time: 0, TimeValid: false}
	if ComparePoint(untimed, a) <= 0 {
		t.Fatal("untimed point should sort after timed points regardless of ordinal")
	}
	if ComparePoint(a, untimed) >= 0 {
		t.Fatal("timed point should sort before untimed")
	}
	otherUntimed := Point{Sample: Sample{Clock: 1, Ordinal: 5}, Time: 0, TimeValid: false}
	if ComparePoint(untimed, otherUntimed) >= 0 {
		t.Fatal("untimed points order by identity")
	}
}
