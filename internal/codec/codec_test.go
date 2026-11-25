package codec

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"quillspan/internal/model"
)

func TestIndependentColumnsReconstructAllBits(t *testing.T) {
	special := []uint64{
		0, 1, 1 << 63, 0x7ff0000000000000, 0xfff0000000000000,
		0x7ff0000000000001, 0x7ff8000000000001, 0xfff8000000000042, math.MaxUint64,
	}
	rng := rand.New(rand.NewPCG(13, 21))
	for size := 1; size <= MaxSamples; size *= 2 {
		for pattern := 0; pattern < 6; pattern++ {
			input := make([]model.Sample, size)
			tick := int64(-100)
			ord := uint64(0)
			for i := range input {
				bits := special[i%len(special)]
				switch pattern {
				case 0:
					tick += 8000
					bits = 1 << 63
				case 1:
					tick += int64(8000 + i/12%2)
					bits = 0x3ff0000000000000 | uint64(i%4096)
				case 2:
					bits = rng.Uint64()
				case 3:
					tick += int64(rng.Uint64() & 0xfffffff)
				case 4:
					tick += int64(i % 912)
				case 5:
					tick += int64(i%2) * 3
				}
				ord += uint64(1 + i%3)
				input[i] = model.Sample{Clock: 5, Tick: tick, Ordinal: ord, Bits: bits}
			}
			for _, policy := range []Policy{Raw, Fast, Balanced} {
				encoded, layout, err := Encode(input, policy)
				if err != nil {
					t.Fatal(err)
				}
				actual, readLayout, err := Decode(encoded)
				if err != nil || readLayout != layout || !slices.Equal(actual, input) {
					t.Fatalf("%d pattern %d policy %s layout %v: roundtrip failed: %v", size, pattern, policy, layout.Names(), err)
				}
			}
		}
	}
}

func TestTickAndOrdinalFullWidth(t *testing.T) {
	samples := []model.Sample{
		{Clock: 1, Tick: math.MinInt64, Ordinal: 0, Bits: 0},
		{Clock: 1, Tick: math.MaxInt64, Ordinal: math.MaxUint64, Bits: 1 << 63},
	}
	for _, option := range []Policy{Raw, Fast, Balanced} {
		body, _, err := Encode(samples, option)
		if err != nil {
			t.Fatal(err)
		}
		points, _, err := Decode(body)
		if err != nil || !slices.Equal(samples, points) {
			t.Fatalf("%s: decode=%v err=%v", option, points, err)
		}
	}
}

func FuzzDecode(f *testing.F) {
	f.Add([]byte{})
	for _, policy := range []Policy{Raw, Fast, Balanced} {
		samples := []model.Sample{{Clock: 1, Ordinal: 0, Tick: -4, Bits: 0}, {Clock: 1, Ordinal: 1, Tick: -2, Bits: 1 << 63}}
		body, _, err := Encode(samples, policy)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(body)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		points, layout, err := Decode(data)
		if err != nil {
			return
		}
		if len(points) != int(layout.Summary.Count) || len(points) > MaxSamples {
			t.Fatal("decoded count escaped envelope")
		}
		for i := 1; i < len(points); i++ {
			if err := model.CheckNext(points[i-1], points[i]); err != nil {
				t.Fatal(err)
			}
		}
	})
}
