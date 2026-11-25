package query

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"quillspan/internal/archive"
	"quillspan/internal/model"
)

const MaxTrials = 31

type Measurement struct {
	SHA256      string         `json:"sha256"`
	Points      uint64         `json:"points"`
	ReadBytes   uint64         `json:"read_bytes"`
	ReadCalls   uint64         `json:"read_calls"`
	DataBodies  uint64         `json:"data_bodies"`
	IndexBodies uint64         `json:"index_bodies"`
	MinNanos    int64          `json:"min_ns"`
	MedianNanos int64          `json:"median_ns"`
	MaxNanos    int64          `json:"max_ns"`
	Scan        archive.Result `json:"scan"`
}

type Crosscheck struct {
	Indexed  Measurement         `json:"indexed"`
	Physical Measurement         `json:"physical"`
	Open     archive.Information `json:"open"`
	Trials   int                 `json:"trials"`
	Equal    bool                `json:"equal"`
}

func Measure(ctx context.Context, a *archive.Archive, options archive.Options, trials int) (Crosscheck, error) {
	result := Crosscheck{Open: a.Info(), Trials: trials}
	if trials < 1 || trials > MaxTrials {
		return result, fmt.Errorf("trials must be between 1 and %d", MaxTrials)
	}
	indexed, physical := options, options
	indexed.Physical = false
	physical.Physical = true
	physical.RequireIndex = false
	var indexedTiming, physicalTiming []int64
	for i := 0; i < trials; i++ {
		// Alternate order to reduce systematic timing bias from file-page cache reuse.
		modes := []struct {
			out    *Measurement
			opts   archive.Options
			timing *[]int64
		}{
			{&result.Indexed, indexed, &indexedTiming},
			{&result.Physical, physical, &physicalTiming},
		}
		if i%2 == 1 {
			modes[0], modes[1] = modes[1], modes[0]
		}
		for _, mode := range modes {
			sample, elapsed, err := measureOnce(ctx, a, mode.opts)
			if err != nil {
				*mode.out = sample
				return result, err
			}
			if i != 0 && !sameWork(*mode.out, sample) {
				return result, errors.New("same archive selection produced different rows or I/O counters between trials")
			}
			*mode.out = sample
			*mode.timing = append(*mode.timing, elapsed)
		}
	}
	recordTiming(&result.Indexed, indexedTiming)
	recordTiming(&result.Physical, physicalTiming)
	result.Equal = result.Indexed.SHA256 == result.Physical.SHA256 &&
		result.Indexed.Points == result.Physical.Points
	return result, nil
}

func measureOnce(ctx context.Context, a *archive.Archive, opts archive.Options) (Measurement, int64, error) {
	digest := sha256.New()
	var output Measurement
	start := time.Now()
	scan, err := a.Visit(ctx, opts, func(s archive.Segment) error {
		for _, p := range s.Points {
			hashPoint(digest, p)
		}
		return nil
	})
	elapsed := time.Since(start).Nanoseconds()
	output.Scan = scan
	output.Points = scan.PublishedSamples
	output.SHA256 = hex.EncodeToString(digest.Sum(nil))
	output.ReadBytes = scan.IO.ReadBytes
	output.ReadCalls = scan.IO.ReadCalls
	output.DataBodies = scan.IO.DataBodies
	output.IndexBodies = scan.IO.IndexBodies
	return output, elapsed, err
}

func hashPoint(target io.Writer, point model.Point) {
	var data [56]byte
	payload := binary.LittleEndian
	payload.PutUint32(data[:], point.Clock)
	payload.PutUint64(data[4:], point.Ordinal)
	payload.PutUint64(data[12:], uint64(point.Tick))
	payload.PutUint64(data[20:], uint64(point.Time))
	payload.PutUint64(data[28:], point.Bits)
	payload.PutUint64(data[36:], uint64(point.Source.Offset))
	payload.PutUint64(data[44:], point.Source.Segment)
	payload.PutUint32(data[52:], point.Source.Row)
	_, _ = target.Write(data[:])
}

func sameWork(a, b Measurement) bool {
	return a.SHA256 == b.SHA256 && a.Points == b.Points && a.Scan.IO == b.Scan.IO &&
		a.Scan.Strategy == b.Scan.Strategy && a.Scan.Complete == b.Scan.Complete
}

func recordTiming(out *Measurement, timing []int64) {
	slices.Sort(timing)
	out.MinNanos = timing[0]
	out.MedianNanos = timing[len(timing)/2]
	out.MaxNanos = timing[len(timing)-1]
}
