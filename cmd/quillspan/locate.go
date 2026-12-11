package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"

	"quillspan/internal/archive"
	"quillspan/internal/bitindex"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

// parseWantedPatterns turns 16-hex-digit arguments into exact uint64 bit
// patterns. Exact parsing keeps +0, -0 and each NaN payload distinct.
func parseWantedPatterns(terms []string) ([]uint64, error) {
	seen := make(map[uint64]struct{}, len(terms))
	out := make([]uint64, 0, len(terms))
	for _, term := range terms {
		bits, err := model.ParseBits(term)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[bits]; dup {
			continue
		}
		seen[bits] = struct{}{}
		out = append(out, bits)
	}
	if len(out) == 0 {
		return nil, errors.New("locate requires at least one 16-hex-digit bit pattern")
	}
	return out, nil
}

func (a application) locate(ctx context.Context, args []string) (int, error) {
	f := a.flags("locate", "-bits HEX[,HEX...] [flags] ARCHIVE")
	read := scanFlags(f)
	bitsFlag := f.String("bits", "", "comma-separated exact binary64 bit patterns (16 hex digits each)")
	buildIndex := f.Bool("build-index", true, "build a sidecar bit index automatically when none is present")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	var terms []string
	if *bitsFlag != "" {
		terms = splitCSV(*bitsFlag)
	}
	want, err := parseWantedPatterns(terms)
	if err != nil {
		return exitUsage, err
	}
	// Disabling the index helper means "do not build or read a sidecar": the
	// lookup then traverses the physical stream like an unindexed archive.
	if !*buildIndex {
		read.physical = true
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

	if *buildIndex {
		if err := ensureBitIndex(ctx, opened); err != nil {
			return 0, err
		}
	}

	writer := bufio.NewWriter(a.out)
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	report, err := opened.Locate(ctx, want, options, func(p model.Point) error {
		return encoder.Encode(query.NewRow(p))
	})
	if flushErr := writer.Flush(); flushErr != nil {
		return 0, flushErr
	}
	if reportErr := writeJSON(a.report, report); reportErr != nil {
		return 0, reportErr
	}
	if err != nil {
		return 0, err
	}
	return status(report.Complete), nil
}

func (a application) bitindex(ctx context.Context, args []string) (int, error) {
	f := a.flags("bitindex", "[-build] ARCHIVE")
	build := f.Bool("build", false, "build or rebuild the sidecar bit index physically")
	readLimit := f.Uint64("read-limit", 0, "maximum bytes read while building (0 means unlimited)")
	scanLimit := f.Int64("scan-limit", archive.DefaultOptions().ScanLimit, "maximum bytes scanned for a lost frame boundary")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()

	identity, err := opened.IndexIdentity()
	if err != nil {
		return 0, err
	}
	if !*build {
		ix, loadErr := bitindex.Load(f.Arg(0), identity)
		if loadErr != nil {
			return 0, loadErr
		}
		return 0, writeJSON(a.out, ix.Stats(sidecarSize(f.Arg(0))))
	}

	ix, scan, buildErr := opened.BuildBitIndex(ctx, *readLimit, *scanLimit)
	if buildErr != nil && !errors.Is(buildErr, context.Canceled) {
		return 0, buildErr
	}
	if saveErr := bitindex.Save(f.Arg(0), ix, identity); saveErr != nil {
		return 0, saveErr
	}
	reply := struct {
		Index bitindex.Stats `json:"index"`
		Scan  archive.Result `json:"build_scan"`
	}{Index: ix.Stats(sidecarSize(f.Arg(0))), Scan: scan}
	if err := writeJSON(a.out, reply); err != nil {
		return 0, err
	}
	if buildErr != nil {
		return 0, buildErr
	}
	return status(scan.Complete), nil
}

// ensureBitIndex creates a sidecar when the archive lacks a usable one. A
// damaged or mismatched sidecar is rebuilt. Building never fails a lookup on
// its own beyond hard read errors: callers may still fall back physically.
func ensureBitIndex(ctx context.Context, opened *archive.Archive) error {
	path := opened.Path()
	if path == "" {
		return nil
	}
	identity, err := opened.IndexIdentity()
	if err != nil {
		return nil
	}
	if _, err := bitindex.Load(path, identity); err == nil {
		return nil
	}
	ix, _, err := opened.BuildBitIndex(ctx, 0, archive.DefaultOptions().ScanLimit)
	if err != nil {
		return err
	}
	return bitindex.Save(path, ix, identity)
}

func sidecarSize(archivePath string) int64 {
	info, err := os.Stat(bitindex.SidecarPath(archivePath))
	if err != nil {
		return 0
	}
	return info.Size()
}

func splitCSV(input string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(input); i++ {
		if i == len(input) || input[i] == ',' {
			token := input[start:i]
			if token != "" {
				out = append(out, token)
			}
			start = i + 1
		}
	}
	return out
}
