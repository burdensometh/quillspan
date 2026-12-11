package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"math"

	"quillspan/internal/archive"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

func (a application) query(ctx context.Context, args []string) (int, error) {
	f := a.flags("query", "[flags] ARCHIVE")
	opts := scanFlags(f)
	order := outputFlags(f)
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	scan, err := opts.options(opened.Catalog())
	if err != nil {
		return exitUsage, err
	}
	writer := bufio.NewWriter(a.out)
	jsonRows := json.NewEncoder(writer)
	result, err := query.Read(ctx, opened, order.selection(scan), func(p model.Point) error {
		return jsonRows.Encode(query.NewRow(p))
	})
	if err := errors.Join(err, writer.Flush(), writeJSON(a.report, result)); err != nil {
		return 0, err
	}
	return status(result.Scan.Complete), nil
}

func (a application) export(ctx context.Context, args []string) (int, error) {
	f := a.flags("export", "[flags] ARCHIVE OUTPUT.csv")
	opts := scanFlags(f)
	order := outputFlags(f)
	gaps := f.Bool("allow-gaps", false, "emit recovered samples even when a selected segment is unreadable")
	if err := parse(f, args, 2); err != nil {
		return exitUsage, err
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	scan, err := opts.options(opened.Catalog())
	if err != nil {
		return exitUsage, err
	}
	var result query.Report
	create := func(target io.Writer) error {
		var err error
		result, err = copyArchiveCSV(ctx, opened, order.selection(scan), *gaps, target)
		return err
	}
	destination := f.Arg(1)
	if destination == "-" {
		err = create(a.out)
	} else {
		if err = opened.CheckDestination(destination); err != nil {
			return 0, err
		}
		err = archive.Atomic(destination, create)
	}
	if err = errors.Join(err, writeJSON(a.report, result)); err != nil {
		return 0, err
	}
	return status(result.Scan.Complete), nil
}

func (a application) compare(ctx context.Context, args []string) (int, error) {
	f := a.flags("compare", "[flags] LEFT RIGHT")
	read := scanFlags(f)
	limit := f.Int("differences", 64, "maximum differing rows to include, apart from counts")
	if err := parse(f, args, 2); err != nil {
		return exitUsage, err
	}
	left, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer left.Close()
	right, err := archive.Open(f.Arg(1))
	if err != nil {
		return 0, err
	}
	defer right.Close()
	leftOptions, err := read.options(left.Catalog())
	if err != nil {
		return exitUsage, err
	}
	rightOptions, err := read.options(right.Catalog())
	if err != nil {
		return exitUsage, err
	}
	reply, err := query.Compare(ctx, left, right, query.CompareOptions{
		Left: leftOptions, Right: rightOptions, Limit: *limit,
	})
	if err = errors.Join(err, writeJSON(a.out, reply)); err != nil {
		return 0, err
	}
	if !reply.Complete {
		return exitIncomplete, nil
	}
	if !reply.EqualData() {
		return exitDifferent, nil
	}
	return 0, nil
}

func (a application) measure(ctx context.Context, args []string) (int, error) {
	f := a.flags("measure", "[flags] ARCHIVE")
	read := scanFlags(f)
	trials := f.Int("trials", 3, "warm requests per access strategy")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	if read.physical {
		return exitUsage, errors.New("measure compares indexed and physical strategies")
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	options, err := read.options(opened.Catalog())
	if err != nil {
		return exitUsage, err
	}
	reply, err := query.Measure(ctx, opened, options, *trials)
	if err = errors.Join(err, writeJSON(a.out, reply)); err != nil {
		return 0, err
	}
	if !reply.Indexed.Scan.Complete || !reply.Physical.Scan.Complete {
		return exitIncomplete, nil
	}
	if !reply.Equal {
		return exitDifferent, nil
	}
	return 0, nil
}

func (a application) envelope(ctx context.Context, args []string) (int, error) {
	f := a.flags("envelope", "-width NANOS [flags] ARCHIVE")
	read := scanFlags(f)
	width := f.Uint64("width", 0, "width of each fixed bucket in shared nanoseconds")
	originValue := int64(0)
	f.Int64Var(&originValue, "origin", 0, "fixed bucket time origin in shared nanoseconds; the same origin lets adjacent windows align and merge (default: -from, anchoring at the window start)")
	f.Int64Var(&originValue, "anchor", 0, "alias for -origin")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	originSet := false
	f.Visit(func(fl *flag.Flag) {
		if fl.Name == "origin" || fl.Name == "anchor" {
			originSet = true
		}
	})
	if read.first == math.MinInt64 && read.last == math.MaxInt64 {
		return exitUsage, errors.New("envelope requires an explicit bounded window")
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	options, err := read.options(opened.Catalog())
	if err != nil {
		return exitUsage, err
	}
	reply, err := query.Envelope(ctx, opened, query.BucketOptions{
		Selection: options, Width: *width, Origin: originValue, OriginSet: originSet,
	})
	if err = errors.Join(err, writeJSON(a.out, reply)); err != nil {
		return 0, err
	}
	return status(reply.Scan.Complete), nil
}

func (a application) nearest(ctx context.Context, args []string) (int, error) {
	f := a.flags("nearest", "-at NANOS [flags] ARCHIVE")
	read := scanFlags(f)
	at := f.Int64("at", 0, "instant at which to look on each side")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	found := false
	f.Visit(func(o *flag.Flag) {
		found = found || o.Name == "at"
	})
	if !found {
		return exitUsage, errors.New("nearest requires -at")
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	options, err := read.options(opened.Catalog())
	if err != nil {
		return exitUsage, err
	}
	reply, err := query.Nearest(ctx, opened, options, *at)
	if err = errors.Join(err, writeJSON(a.out, reply)); err != nil {
		return 0, err
	}
	return status(reply.Scan.Complete), nil
}
