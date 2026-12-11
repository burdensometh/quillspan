package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"quillspan/internal/archive"
	"quillspan/internal/lineage"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

// lineageMapFlags collects every accepted spelling of the lineage map path so
// callers using either the documented name or common aliases work.
type lineageMapFlags struct {
	path string
}

func registerLineageMapFlags(f *flag.FlagSet) *lineageMapFlags {
	lm := new(lineageMapFlags)
	f.StringVar(&lm.path, "map", "", "lineage JSON map path (default: embedded record or sidecar next to DERIVED)")
	f.StringVar(&lm.path, "lineage", "", "lineage JSON map path (alias of -map)")
	f.StringVar(&lm.path, "lineage-path", "", "lineage JSON map path (alias of -map)")
	f.StringVar(&lm.path, "source-map", "", "lineage JSON map path (alias of -map)")
	f.StringVar(&lm.path, "provenance", "", "lineage JSON map path (alias of -map)")
	return lm
}

// loadTraceDocument resolves the lineage document from an explicit map file,
// the embedded lineage frame, or a conventional sidecar path next to the
// derived archive.
func loadTraceDocument(derived *archive.Archive, derivedPath string, explicit string) (*lineage.Document, string, error) {
	if explicit != "" {
		doc, err := lineage.LoadFile(explicit)
		return doc, explicit, err
	}
	if doc := derived.Lineage(); doc != nil {
		return doc, "<embedded>", nil
	}
	if sidecar := discoverSidecar(derivedPath); sidecar != "" {
		doc, err := lineage.LoadFile(sidecar)
		return doc, sidecar, err
	}
	return nil, "", errors.New("no lineage record found: pass -map MAP.json or repack with -lineage")
}

func discoverSidecar(archivePath string) string {
	candidates := []string{
		archivePath + ".lineage.json",
		archivePath + ".lineage",
		archivePath + ".map.json",
		archivePath + ".provenance.json",
	}
	if strings.HasSuffix(strings.ToLower(archivePath), ".qsp") && len(archivePath) > 4 {
		base := archivePath[:len(archivePath)-4]
		candidates = append(candidates,
			base+".lineage.json",
			base+".lineage",
			base+".map.json",
		)
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func (a application) trace(ctx context.Context, args []string) (int, error) {
	f := a.flags("trace", "[flags] DERIVED [SOURCE]")
	mapFlags := registerLineageMapFlags(f)
	direction := f.String("direction", "auto", "input side: new-to-old, old-to-new or auto")
	side := f.String("side", "", "input side: new or old (alias of -direction)")
	offset := f.Int64("offset", -1, "envelope byte offset of the queried point (with -row)")
	row := f.Int("row", -1, "zero-based row within the segment at -offset")
	newOffset := f.Int64("new-offset", -1, "new-side envelope byte offset for a new-to-old lookup")
	newRow := f.Int("new-row", -1, "new-side zero-based row")
	oldOffset := f.Int64("old-offset", -1, "old-side envelope byte offset for an old-to-new lookup")
	oldRow := f.Int("old-row", -1, "old-side zero-based row")
	clockTerm := f.String("clock", "", "clock ID or name for an identity lookup")
	ordinal := f.Uint64("ordinal", 0, "ordinal for an identity lookup (with -clock)")
	keyText := f.String("key", "", "identity key CLOCK:ORDINAL")
	all := f.Bool("all", false, "verify and list every mapped record")

	if err := f.Parse(args); err != nil {
		return exitUsage, err
	}
	positionals := f.Args()
	derivedPath, sourcePath, mapFromPositional, err := classifyTracePositionals(positionals)
	if err != nil {
		return exitUsage, err
	}
	if mapFlags.path == "" && mapFromPositional != "" {
		mapFlags.path = mapFromPositional
	}

	derived, err := archive.Open(derivedPath)
	if err != nil {
		return 0, err
	}
	defer derived.Close()

	doc, _, err := loadTraceDocument(derived, derivedPath, mapFlags.path)
	if err != nil {
		return 0, err
	}

	var source *archive.Archive
	if sourcePath != "" {
		source, err = archive.Open(sourcePath)
		if err != nil {
			return 0, err
		}
		defer source.Close()
	}

	dir, err := normalizeDirection(*direction, *side)
	if err != nil {
		return exitUsage, err
	}
	if err := checkPair("", offset, row); err != nil {
		return exitUsage, err
	}
	if err := checkPair("new", newOffset, newRow); err != nil {
		return exitUsage, err
	}
	if err := checkPair("old", oldOffset, oldRow); err != nil {
		return exitUsage, err
	}
	// When only the old-side coordinates are supplied and no explicit side was
	// chosen, infer an old-to-new lookup.
	if dir == query.DirectionNewToOld && *direction == "" && *side == "" &&
		*oldOffset >= 0 && *oldRow >= 0 && *newOffset < 0 && *newRow < 0 &&
		*offset < 0 && *row < 0 {
		dir = query.DirectionOldToNew
	}

	// Full-document verification when no point selector was given.
	coordinateGiven := (*offset >= 0 && *row >= 0) || (*newOffset >= 0 && *newRow >= 0) || (*oldOffset >= 0 && *oldRow >= 0)
	identityGiven := *clockTerm != "" || *keyText != ""
	if *all || (!coordinateGiven && !identityGiven) {
		report := query.TraceAll(ctx, derived, source, doc)
		if err := writeJSON(a.out, report); err != nil {
			return 0, err
		}
		return traceExit(report.Status, report.OK, report.Reason, report.Source)
	}

	q := query.TraceQuery{Direction: dir, Offset: -1, Row: -1}
	switch {
	case *newOffset >= 0 && *newRow >= 0:
		q.Direction = query.DirectionNewToOld
		q.Offset, q.Row = *newOffset, *newRow
	case *oldOffset >= 0 && *oldRow >= 0:
		q.Direction = query.DirectionOldToNew
		q.Offset, q.Row = *oldOffset, *oldRow
	case *offset >= 0 && *row >= 0:
		q.Offset, q.Row = *offset, *row
	default:
		key, err := resolveTraceKey(derived.Catalog(), *clockTerm, *ordinal, *keyText, f)
		if err != nil {
			return exitUsage, err
		}
		q.Key = &key
	}

	reply := query.TraceOne(ctx, derived, source, doc, q)
	if err := writeJSON(a.out, reply); err != nil {
		return 0, err
	}
	return traceExit(reply.Status, reply.OK, reply.Reason, reply.Source)
}

// checkPair ensures offset and row are supplied together. Both defaults are
// -1 (unset); a supplied coordinate requires its companion.
func checkPair(name string, offset *int64, row *int) error {
	if (*offset < 0) == (*row < 0) {
		return nil
	}
	if name == "" {
		return errors.New("-offset and -row must be given together")
	}
	return fmt.Errorf("-%s-offset and -%s-row must be given together", name, name)
}

// classifyTracePositionals accepts the documented `DERIVED [SOURCE]` order and
// any permutation of the three optional artifacts: the derived archive, the
// source archive and the JSON lineage map (the latter is detected by content).
func classifyTracePositionals(args []string) (derived, source, mapPath string, err error) {
	if len(args) < 1 || len(args) > 3 {
		return "", "", "", fmt.Errorf("expected 1 to 3 positional arguments (DERIVED [SOURCE] [-map MAP])")
	}
	var archivePaths, mapPaths []string
	for _, path := range args {
		switch {
		case looksLikeLineageFile(path):
			mapPaths = append(mapPaths, path)
		case hasArchiveMagic(path):
			archivePaths = append(archivePaths, path)
		default:
			// Let archive.Open report the filesystem or signature error.
			archivePaths = append(archivePaths, path)
		}
	}
	if len(mapPaths) > 1 {
		return "", "", "", errors.New("at most one lineage map may be supplied positionally")
	}
	if len(archivePaths) == 0 {
		return "", "", "", errors.New("DERIVED archive is required")
	}
	if len(mapPaths) == 1 {
		mapPath = mapPaths[0]
	}
	derived = archivePaths[0]
	if len(archivePaths) >= 2 {
		source = archivePaths[1]
	}
	return derived, source, mapPath, nil
}

func hasArchiveMagic(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	var magic [8]byte
	n, err := file.Read(magic[:])
	return err == nil && n == 8 && string(magic[:]) == "QUILLSPN"
}

func looksLikeLineageFile(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	doc, err := lineage.DecodeJSON(data)
	return err == nil && doc.Kind == lineage.Kind
}

func normalizeDirection(direction, side string) (string, error) {
	dir := strings.TrimSpace(direction)
	if dir == "auto" || dir == "" {
		dir = strings.TrimSpace(side)
	}
	switch dir {
	case "", "auto", "new":
		return query.DirectionNewToOld, nil
	case "new-to-old":
		return query.DirectionNewToOld, nil
	case "old-to-new", "old":
		return query.DirectionOldToNew, nil
	default:
		return "", fmt.Errorf("direction must be new-to-old or old-to-new, got %q", direction)
	}
}

func resolveTraceKey(cat model.Catalog, clockTerm string, ordinal uint64, keyText string, f *flag.FlagSet) (model.Key, error) {
	if keyText != "" {
		clockPart, ordinalPart, ok := strings.Cut(keyText, ":")
		if !ok {
			return model.Key{}, errors.New("-key must be CLOCK:ORDINAL")
		}
		id, err := resolveClockID(cat, clockPart)
		if err != nil {
			return model.Key{}, err
		}
		var ord uint64
		if _, err := fmt.Sscanf(strings.TrimSpace(ordinalPart), "%d", &ord); err != nil {
			return model.Key{}, fmt.Errorf("key ordinal: %w", err)
		}
		return model.Key{Clock: id, Ordinal: ord}, nil
	}
	if clockTerm == "" {
		return model.Key{}, errors.New("identity lookup requires -clock and -ordinal or -key CLOCK:ORDINAL")
	}
	ordinalSet := false
	f.Visit(func(fl *flag.Flag) {
		if fl.Name == "ordinal" {
			ordinalSet = true
		}
	})
	if !ordinalSet {
		return model.Key{}, errors.New("identity lookup requires -ordinal together with -clock")
	}
	id, err := resolveClockID(cat, clockTerm)
	if err != nil {
		return model.Key{}, err
	}
	return model.Key{Clock: id, Ordinal: ordinal}, nil
}

func resolveClockID(cat model.Catalog, term string) (uint32, error) {
	ids, err := model.ParseClocks(cat, []string{term})
	if err != nil {
		return 0, err
	}
	for id := range ids {
		return id, nil
	}
	return 0, fmt.Errorf("clock %q did not resolve", term)
}

// traceExit maps engine statuses to the process status conventions.
func traceExit(status string, ok bool, reason string, source *query.SourceCheck) (int, error) {
	switch status {
	case query.StatusMatched, query.StatusOutsideCrop, query.StatusNotRetained, query.StatusAllVerified:
		return 0, nil
	case query.StatusSourceMismatch:
		detail := reason
		if source != nil && source.Detail != "" {
			detail = source.Detail
		}
		return exitFailure, fmt.Errorf("lineage source mismatch rejected: %s", detail)
	case query.StatusUnreadable:
		return exitIncomplete, errors.New("trace could not read one of the mapped positions")
	case query.StatusUnmapped, query.StatusVerifyFailed:
		if reason != "" {
			return exitIncomplete, errors.New(reason)
		}
		return exitIncomplete, errors.New("lineage correspondence verification failed")
	default:
		if !ok && reason != "" {
			return exitFailure, errors.New(reason)
		}
		return 0, nil
	}
}
