package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"quillspan/internal/query"
)

// envelopeMerge combines two or more envelope JSON reports that were computed
// over separate windows with the same fixed -origin and -width. It fuses
// buckets that share a grid position and audits the window geometry for
// overlaps and gaps.
func (a application) envelopeMerge(_ context.Context, args []string) (int, error) {
	f := a.flags("envelope-merge", "[flags] ENVELOPE_JSON [ENVELOPE_JSON ...]")
	if err := f.Parse(args); err != nil {
		return exitUsage, err
	}
	paths := f.Args()
	if len(paths) == 0 {
		return exitUsage, errors.New("envelope-merge requires at least one envelope JSON file (use - to read JSON report(s) from stdin)")
	}
	var reports []query.Buckets
	for i, path := range paths {
		read, err := readEnvelopeReports(a, path)
		if err != nil {
			return 0, fmt.Errorf("envelope-merge report input %d (%s): %w", i+1, path, err)
		}
		reports = append(reports, read...)
	}
	if len(reports) == 0 {
		return exitUsage, errors.New("envelope-merge did not find any envelope JSON report in the supplied inputs")
	}
	merged, err := query.MergeEnvelopes(reports)
	if err != nil {
		return exitUsage, err
	}
	if err := writeJSON(a.out, merged); err != nil {
		return 0, err
	}
	return status(merged.Complete), nil
}

// readEnvelopeReports decodes one file argument. A normal envelope run is one
// JSON object, but concatenated objects or JSON Lines (for example
// `cat w1.json w2.json | envelope-merge -`) are accepted as multiple reports.
func readEnvelopeReports(a application, path string) ([]query.Buckets, error) {
	var reader io.Reader
	var file *os.File
	if path == "-" {
		reader = a.in
	} else {
		var err error
		file, err = os.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		reader = file
	}
	decoder := json.NewDecoder(reader)
	var reports []query.Buckets
	for {
		var report query.Buckets
		if err := decoder.Decode(&report); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		reports = append(reports, report)
	}
	return reports, nil
}
