package main

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"strconv"
	"strings"

	"quillspan/internal/archive"
	"quillspan/internal/codec"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

type selectorFlags struct {
	first        int64
	last         int64
	fromSet      bool
	toSet        bool
	clock        string
	ordinals     string
	physical     bool
	requireIndex bool
	readLimit    uint64
	scanLimit    int64
}

// int64TimeValue records both the parsed nanosecond value and whether the flag
// was explicitly provided, so a bare query keeps the time axis unconstrained
// (and therefore includes points without a projectable common time).
type int64TimeValue struct {
	dst *int64
	set *bool
}

func (v *int64TimeValue) Set(text string) error {
	value, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	if err != nil {
		return err
	}
	*v.dst = value
	if v.set != nil {
		*v.set = true
	}
	return nil
}

func (v *int64TimeValue) String() string {
	if v.dst == nil {
		return "0"
	}
	return strconv.FormatInt(*v.dst, 10)
}

func scanFlags(f *flag.FlagSet) *selectorFlags {
	b := archive.DefaultOptions()
	o := new(selectorFlags)
	o.first = math.MinInt64
	o.last = math.MaxInt64
	f.Var(&int64TimeValue{dst: &o.first, set: &o.fromSet}, "from", "inclusive first shared nanosecond")
	f.Var(&int64TimeValue{dst: &o.last, set: &o.toSet}, "to", "inclusive last shared nanosecond")
	f.StringVar(&o.clock, "clock", "", "comma-separated clock IDs or names")
	f.StringVar(&o.ordinals, "ordinals", "", "inclusive ordinal range FIRST:LAST")
	f.BoolVar(&o.physical, "physical", false, "traverse the physical stream")
	f.BoolVar(&o.requireIndex, "require-index", false, "fail instead of using the physical fallback")
	f.Uint64Var(&o.readLimit, "read-limit", 0, "maximum bytes read after open (0 means unlimited)")
	f.Int64Var(&o.scanLimit, "scan-limit", b.ScanLimit, "maximum bytes examined while looking for a lost frame boundary")
	return o
}

func (o *selectorFlags) options(c model.Catalog) (archive.Options, error) {
	timeExplicit := o.fromSet || o.toSet
	result := archive.Options{
		Filter: model.Filter{
			Window:       model.Window{First: o.first, Last: o.last},
			AllowUntimed: !timeExplicit,
		},
		Physical: o.physical, RequireIndex: o.requireIndex, ReadLimit: o.readLimit, ScanLimit: o.scanLimit,
	}
	if o.clock != "" {
		ids, err := model.ParseClocks(c, []string{o.clock})
		if err != nil {
			return result, err
		}
		result.Filter.Clocks = ids
	}
	if o.ordinals != "" {
		rangeFilter, err := parseOrdinals(o.ordinals)
		if err != nil {
			return result, err
		}
		result.Filter.Ordinals = &rangeFilter
	}
	return result, result.Filter.Validate(c)
}

func parseOrdinals(input string) (model.OrdinalRange, error) {
	first, last, ok := strings.Cut(input, ":")
	if !ok {
		return model.OrdinalRange{}, errors.New("ordinals must be FIRST:LAST")
	}
	firstValue, err := strconv.ParseUint(first, 10, 64)
	if err != nil {
		return model.OrdinalRange{}, fmt.Errorf("first ordinal: %w", err)
	}
	lastValue, err := strconv.ParseUint(last, 10, 64)
	if err != nil {
		return model.OrdinalRange{}, fmt.Errorf("last ordinal: %w", err)
	}
	return model.OrdinalRange{First: firstValue, Last: lastValue}, nil
}

type writerFlags struct {
	version uint
	size    int
	policy  string
}

func buildFlags(f *flag.FlagSet) *writerFlags {
	base := archive.DefaultWriteOptions()
	o := new(writerFlags)
	f.UintVar(&o.version, "format", uint(base.Version), "archive format 1 (flat) or 2 (paged)")
	f.IntVar(&o.size, "segment", base.SegmentSamples, "maximum samples per independently encoded segment")
	f.StringVar(&o.policy, "compression", string(base.Policy), "compression policy: balanced, fast, raw")
	return o
}

func (o writerFlags) options() (archive.WriteOptions, error) {
	if o.version != 1 && o.version != 2 {
		return archive.WriteOptions{}, errors.New("format must be 1 or 2")
	}
	policy := codec.Policy(o.policy)
	if err := policy.Validate(); err != nil {
		return archive.WriteOptions{}, err
	}
	if o.size < 1 || o.size > codec.MaxSamples {
		return archive.WriteOptions{}, fmt.Errorf("segment must be between 1 and %d samples", codec.MaxSamples)
	}
	return archive.WriteOptions{Version: byte(o.version), SegmentSamples: o.size, Policy: policy}, nil
}

type orderFlags struct {
	order string
	limit int
}

func outputFlags(f *flag.FlagSet) *orderFlags {
	o := new(orderFlags)
	f.StringVar(&o.order, "order", string(query.Physical), "output order: physical, time or identity")
	f.IntVar(&o.limit, "limit", 0, "maximum rows to emit (0 means all)")
	return o
}

func (o orderFlags) selection(base archive.Options) query.Selection {
	return query.Selection{Order: query.Order(o.order), Limit: o.limit, Options: base}
}
