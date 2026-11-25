package model

import (
	"math"
	"math/big"
	"math/rand/v2"
	"strings"
	"testing"
)

func TestProjectionAgainstUnboundedArithmetic(t *testing.T) {
	cases := [][3]int64{
		{math.MinInt64, 2, math.MaxInt64}, {math.MaxInt64, 2, math.MinInt64 / 2},
		{0, 1, math.MinInt64}, {0, 1, math.MaxInt64}, {math.MinInt64, 1, -1}, {math.MaxInt64, 1, 1},
		{math.MaxInt64, math.MaxInt64, -2}, {math.MinInt64, math.MaxInt64, 2},
	}
	rng := rand.New(rand.NewPCG(71, 8))
	for i := 0; i < 4000; i++ {
		cases = append(cases, [3]int64{int64(rng.Uint64()), int64(rng.Uint64()>>1) | 1, int64(rng.Uint64())})
	}
	for _, c := range cases {
		clock := Clock{ID: 1, Name: "a", Origin: c[0], Step: uint64(c[1])}
		got, err := clock.Project(c[2])
		want := new(big.Int).Mul(big.NewInt(c[1]), big.NewInt(c[2]))
		want.Add(want, big.NewInt(c[0]))
		if (err == nil) != want.IsInt64() || err == nil && got != want.Int64() {
			t.Fatalf("project %v: got %d, %v; want %s", c, got, err, want)
		}
	}
}

func TestExchangeRoundtrip(t *testing.T) {
	text := "clock,2,wide,-4,2\nclock,1,\"name,comma\",0,1\npoint,2,4,-4,8000000000000000\npoint,1,0,92,7ff0000000000001\n"
	in := NewImport(strings.NewReader(text))
	cat, err := in.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	destination, err := NewExport(&out, cat)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		point, err := in.Next()
		if err != nil {
			t.Fatal(err)
		}
		if err := destination.Point(point); err != nil {
			t.Fatal(err)
		}
	}
	if err := destination.Close(); err != nil {
		t.Fatal(err)
	}
	want := "clock,1,\"name,comma\",0,1\nclock,2,wide,-4,2\npoint,2,4,-4,8000000000000000\npoint,1,0,92,7ff0000000000001\n"
	if out.String() != want {
		t.Fatalf("exchange = %q", out.String())
	}
}
