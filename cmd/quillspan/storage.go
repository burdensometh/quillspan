package main

import (
	"context"
	"errors"
	"io"
	"os"

	"quillspan/internal/archive"
	"quillspan/internal/index"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

func (a application) seal(_ context.Context, args []string) (int, error) {
	f := a.flags("seal", "[flags] INPUT.csv ARCHIVE")
	build := buildFlags(f)
	if err := parse(f, args, 2); err != nil {
		return exitUsage, err
	}
	opts, err := build.options()
	if err != nil {
		return exitUsage, err
	}
	input := a.in
	if f.Arg(0) != "-" {
		file, err := os.Open(f.Arg(0))
		if err != nil {
			return 0, err
		}
		defer file.Close()
		if err := distinct(file, f.Arg(1)); err != nil {
			return 0, err
		}
		input = file
	}
	result, err := archive.ImportFile(input, f.Arg(1), opts)
	if err != nil {
		return 0, err
	}
	return 0, writeJSON(a.out, result)
}

func distinct(source *os.File, destination string) error {
	stat, err := os.Stat(destination)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	prior, err := source.Stat()
	if err != nil {
		return err
	}
	if os.SameFile(stat, prior) {
		return errors.New("input and output identify the same file")
	}
	return nil
}

func (a application) info(_ context.Context, args []string) (int, error) {
	f := a.flags("info", "[flags] ARCHIVE")
	pages := f.Bool("pages", false, "include decoded paged-root descriptors")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	reply := struct {
		archive.Information
		Pages []index.Page `json:"pages,omitempty"`
	}{Information: opened.Info()}
	if *pages {
		reply.Pages = opened.Pages()
	}
	return 0, writeJSON(a.out, reply)
}

func (a application) verify(ctx context.Context, args []string) (int, error) {
	f := a.flags("verify", "[flags] ARCHIVE")
	byteLimit := f.Uint64("read-limit", 0, "maximum bytes read after open")
	scanLimit := f.Int64("scan-limit", archive.DefaultOptions().ScanLimit, "maximum bytes to scan for lost frame boundaries")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	result, err := opened.Audit(ctx, *byteLimit, *scanLimit)
	if output := writeJSON(a.out, result); output != nil {
		return 0, output
	}
	if err != nil {
		return 0, err
	}
	return status(result.Healthy()), nil
}

func (a application) segment(ctx context.Context, args []string) (int, error) {
	f := a.flags("segment", "-offset BYTE [flags] ARCHIVE")
	offset := f.Int64("offset", -1, "absolute start of the segment envelope")
	row := f.Int("row", -1, "show this zero-based sample row (omit for summary)")
	byteLimit := f.Uint64("read-limit", 0, "maximum bytes read after open")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	if *offset < 0 || *row < -1 || *row > int(^uint32(0)>>1) {
		return exitUsage, errors.New("expected a nonnegative offset and a valid optional row")
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	result, err := opened.SegmentAt(ctx, *offset, *byteLimit)
	if err != nil {
		return 0, err
	}
	reply := struct {
		Entry     *index.Entry   `json:"entry,omitempty"`
		Lanes     *[3]string     `json:"lanes,omitempty"`
		LaneBytes *[3]uint32     `json:"lane_bytes,omitempty"`
		Work      any            `json:"io"`
		Point     *query.Row     `json:"point,omitempty"`
		Issue     *archive.Issue `json:"issue,omitempty"`
	}{Work: result.Work, Issue: result.Issue}
	if s := result.Segment; s != nil {
		reply.Entry = &s.Entry
		lanes := s.Layout.Names()
		reply.Lanes = &lanes
		reply.LaneBytes = &s.Layout.Widths
		if *row >= 0 {
			p, err := s.PointAt(uint32(*row))
			if err != nil {
				return 0, err
			}
			item := query.NewRow(p)
			reply.Point = &item
		}
	}
	return status(result.Issue == nil), writeJSON(a.out, reply)
}

func (a application) repack(ctx context.Context, args []string) (int, error) {
	f := a.flags("repack", "[flags] ARCHIVE OUTPUT")
	scan := scanFlags(f)
	build := buildFlags(f)
	gaps := f.Bool("allow-gaps", false, "publish the recovered samples even when physical data are unreadable")
	restrict := f.Bool("selected-catalog", false, "include only clocks selected for copying")
	lineagePath := f.String("lineage", "", "write a bidirectional source map JSON at PATH and embed a copy in OUTPUT")
	lineageMapAlias := f.String("source-map", "", "alias for -lineage")
	lineagePathAlias := f.String("lineage-path", "", "alias for -lineage")
	mapAlias := f.String("map", "", "alias for -lineage")
	provenanceAlias := f.String("provenance", "", "alias for -lineage")
	withLineage := f.Bool("with-lineage", false, "write the source map next to OUTPUT as OUTPUT.lineage.json")
	if err := parse(f, args, 2); err != nil {
		return exitUsage, err
	}
	mapPath := *lineagePath
	for _, candidate := range []string{*lineageMapAlias, *lineagePathAlias, *mapAlias, *provenanceAlias} {
		if mapPath == "" {
			mapPath = candidate
		}
	}
	if mapPath == "" && *withLineage {
		mapPath = f.Arg(1) + ".lineage.json"
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	sel, err := scan.options(opened.Catalog())
	if err != nil {
		return exitUsage, err
	}
	if sel.RequireIndex {
		return exitUsage, errors.New("repack independently traverses physical samples")
	}
	out, err := build.options()
	if err != nil {
		return exitUsage, err
	}
	report, err := opened.Repack(ctx, f.Arg(1), archive.RepackOptions{
		Selection: sel, Write: out, AllowGaps: *gaps, UseSelectedClocks: *restrict, LineagePath: mapPath,
	})
	if output := writeJSON(a.out, report); output != nil {
		return 0, output
	}
	if err != nil {
		return 0, err
	}
	return status(report.Read.Complete), nil
}

func copyArchiveCSV(ctx context.Context, opened *archive.Archive, selection query.Selection, allowGaps bool, w io.Writer) (query.Report, error) {
	csv, err := model.NewExport(w, opened.Catalog())
	if err != nil {
		return query.Report{}, err
	}
	result, err := query.Read(ctx, opened, selection, func(point model.Point) error {
		return csv.Point(point.Sample)
	})
	if err = errors.Join(err, csv.Close()); err != nil {
		return result, err
	}
	if !result.Scan.Complete && !allowGaps {
		return result, archive.ErrIncomplete
	}
	return result, nil
}
