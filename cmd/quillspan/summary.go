package main

import (
	"context"
	"errors"

	"quillspan/internal/archive"
	"quillspan/internal/query"
)

func (a application) fingerprint(ctx context.Context, args []string) (int, error) {
	f := a.flags("fingerprint", "[flags] ARCHIVE")
	read := scanFlags(f)
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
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
	reply, err := query.Digest(ctx, opened, options)
	if err = errors.Join(err, writeJSON(a.out, reply)); err != nil {
		return 0, err
	}
	return status(reply.Scan.Complete), nil
}

func (a application) cadence(ctx context.Context, args []string) (int, error) {
	f := a.flags("cadence", "[flags] ARCHIVE")
	read := scanFlags(f)
	top := f.Int("top", 10, "maximum largest intervals to show per clock")
	threshold := f.Uint64("threshold", 0, "report intervals larger than this many nanoseconds")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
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
	reply, err := query.Cadence(ctx, opened, query.CadenceOptions{
		Selection: options, Top: *top, Threshold: *threshold,
	})
	if err = errors.Join(err, writeJSON(a.out, reply)); err != nil {
		return 0, err
	}
	return status(reply.Scan.Complete), nil
}
