package query

import (
	"context"
	"encoding/hex"
	"errors"
	"hash"

	"quillspan/internal/archive"
	"quillspan/internal/lineage"
	"quillspan/internal/model"
)

type ClockDigest struct {
	Clock   model.Clock `json:"clock"`
	SHA256  string      `json:"sha256"`
	Samples uint64      `json:"samples"`
	First   *Row        `json:"first,omitempty"`
	Last    *Row        `json:"last,omitempty"`
}

type Fingerprint struct {
	Scan   archive.Result `json:"scan"`
	Clocks []ClockDigest  `json:"clocks"`
}

type digestState struct {
	counter     uint64
	first, last model.Point
	hash        hash.Hash
}

// Describe the delivered point stream independently of the archive layout.
// The result uses individual clocks so buffered interleaving cannot change it.
func Digest(ctx context.Context, a *archive.Archive, opts archive.Options) (Fingerprint, error) {
	var result Fingerprint
	if opts.RequireIndex {
		return result, errors.New("fingerprint requires an independent physical pass")
	}
	opts.Physical = true
	clockStates := make(map[uint32]*digestState)
	for _, clock := range a.Catalog().Clocks() {
		if opts.Filter.AcceptClock(clock.ID) {
			clockStates[clock.ID] = &digestState{hash: lineage.ClockHash(clock)}
		}
	}
	var err error
	result.Scan, err = a.Visit(ctx, opts, func(s archive.Segment) error {
		state := clockStates[s.Entry.Clock]
		if state == nil {
			return errors.New("fingerprint received unselected clock")
		}
		for _, point := range s.Points {
			if state.counter == 0 {
				state.first = point
			}
			state.counter++
			state.last = point
			lineage.WriteIdentity(state.hash, point)
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	result.Clocks = make([]ClockDigest, 0, len(clockStates))
	for _, clock := range a.Catalog().Clocks() {
		state := clockStates[clock.ID]
		if state == nil {
			continue
		}
		r := ClockDigest{Clock: clock, Samples: state.counter, SHA256: hex.EncodeToString(state.hash.Sum(nil))}
		if state.counter != 0 {
			first, last := NewRow(state.first), NewRow(state.last)
			r.First = &first
			r.Last = &last
		}
		result.Clocks = append(result.Clocks, r)
	}
	return result, nil
}
