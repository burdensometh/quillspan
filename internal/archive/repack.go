package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"quillspan/internal/lineage"
	"quillspan/internal/model"
)

var ErrIncomplete = errors.New("operation encountered unreadable or uncertain sample data")

type RepackOptions struct {
	Selection         Options
	Write             WriteOptions
	AllowGaps         bool
	UseSelectedClocks bool
	// LineagePath, when non-empty, writes a JSON provenance sidecar at this
	// path and embeds the same mapping document as a lineage frame in the
	// published archive. Both artifacts are staged and published only after
	// the repack produces successfully.
	LineagePath string
}

type RepackReceipt struct {
	Read      Result          `json:"read"`
	Write     WriteReceipt    `json:"write"`
	Published bool            `json:"published"`
	Lineage   *LineageReceipt `json:"lineage,omitempty"`
}

// LineageReceipt reports the provenance artifacts produced by a repack.
type LineageReceipt struct {
	Path         string `json:"path"`
	MapPath      string `json:"map_path,omitempty"`
	Records      int    `json:"records"`
	Embedded     bool   `json:"embedded"`
	SourceSHA256 string `json:"source_sha256,omitempty"`
	MapBytes     int64  `json:"map_bytes"`
}

func (a *Archive) Repack(ctx context.Context, target string, options RepackOptions) (RepackReceipt, error) {
	var receipt RepackReceipt
	if err := a.CheckDestination(target); err != nil {
		return receipt, err
	}
	mapPath := options.LineagePath
	if mapPath != "" {
		if err := a.checkLineageDestination(target, mapPath); err != nil {
			return receipt, err
		}
	}
	cat := a.catalog
	if options.UseSelectedClocks {
		subset, err := model.SelectCatalog(cat, options.Selection.Filter.Clocks)
		if err != nil {
			return receipt, err
		}
		cat = subset
	}
	options.Selection.Physical = true

	var builder *lineage.Builder
	if mapPath != "" {
		source := lineage.Source{
			Path:     a.SourcePath(),
			Revision: a.head.Version,
			Catalog:  a.catalog.Clocks(),
		}
		if sum, size, ok := a.FileIdentity(); ok {
			source.SHA256 = sum
			source.Size = size
		}
		source.Fingerprints = a.sourceFingerprints(ctx)
		crop := lineage.CropFromFilter(options.Selection.Filter, options.UseSelectedClocks, options.AllowGaps)
		builder = lineage.NewBuilder(source, lineage.Derived{Path: target, Revision: options.Write.Version}, crop)
	}

	produce := func(writer io.Writer) error {
		created, err := NewWriter(writer, cat, options.Write)
		if err != nil {
			return err
		}
		if builder != nil {
			created.SetLineage(builder)
		}
		receipt.Read, err = a.Visit(ctx, options.Selection, func(s Segment) error {
			for _, p := range s.Points {
				if err := created.AddPoint(p); err != nil {
					return fmt.Errorf("source %d row %d: %w", p.Source.Offset, p.Source.Row, err)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if !receipt.Read.Complete && !options.AllowGaps {
			return ErrIncomplete
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		receipt.Write, err = created.Finish()
		return err
	}

	if mapPath == "" {
		err := Atomic(target, produce)
		receipt.Published = err == nil
		return receipt, err
	}

	// Publish the archive and the lineage sidecar as a pair: both are fully
	// produced into same-directory staged files before either destination is
	// renamed, so a failed repack leaves any pre-existing archive and map
	// untouched.
	archiveTarget, err := newTarget(target)
	if err != nil {
		return receipt, err
	}
	defer archiveTarget.close()
	mapTarget, err := newTarget(mapPath)
	if err != nil {
		return receipt, err
	}
	defer mapTarget.close()

	if err := produce(archiveTarget.file); err != nil {
		return receipt, err
	}
	archiveSHA, archiveSize, err := hashOpenFile(archiveTarget.file)
	if err != nil {
		return receipt, err
	}
	doc := builder.Document()
	doc.Derived.Path = target
	doc.Derived.SHA256 = archiveSHA
	doc.Derived.Size = archiveSize
	mapData, err := doc.EncodeJSON()
	if err != nil {
		return receipt, err
	}
	if n, err := mapTarget.file.Write(mapData); err != nil {
		return receipt, fmt.Errorf("write lineage map: %w", err)
	} else if n != len(mapData) {
		return receipt, io.ErrShortWrite
	}
	if err := archiveTarget.publish(); err != nil {
		return receipt, err
	}
	if err := mapTarget.publish(); err != nil {
		return receipt, err
	}
	receipt.Published = true
	receipt.Lineage = &LineageReceipt{
		Path:         mapPath,
		MapPath:      mapPath,
		Records:      len(doc.Records),
		Embedded:     true,
		SourceSHA256: doc.Source.SHA256,
		MapBytes:     int64(len(mapData)),
	}
	return receipt, nil
}

// sourceFingerprints runs one full physical pass over the source so the lineage
// binds the complete original content rather than only the cropped selection.
func (a *Archive) sourceFingerprints(ctx context.Context) []lineage.ClockPrint {
	printer := lineage.NewFingerprinter(a.catalog)
	opts := DefaultOptions()
	opts.Physical = true
	_, _ = a.Visit(ctx, opts, func(s Segment) error {
		for _, p := range s.Points {
			printer.Observe(p)
		}
		return nil
	})
	return printer.Prints()
}

func (a *Archive) checkLineageDestination(archivePath, mapPath string) error {
	if samePath(archivePath, mapPath) {
		return errors.New("lineage map path must differ from the archive output path")
	}
	// The map must not overwrite the source archive itself.
	if a.file != nil {
		if info, err := os.Stat(mapPath); err == nil {
			if sourceInfo, statErr := a.file.Stat(); statErr == nil && os.SameFile(info, sourceInfo) {
				return errors.New("lineage map path identifies the source archive")
			}
		}
	}
	return nil
}

func samePath(a, b string) bool {
	if aa, err := os.Stat(a); err == nil {
		if bb, err := os.Stat(b); err == nil && os.SameFile(aa, bb) {
			return true
		}
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func hashOpenFile(file *os.File) (string, int64, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	digest := sha256.New()
	n, err := io.Copy(digest, file)
	if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil && err == nil {
		err = seekErr
	}
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(digest.Sum(nil)), n, nil
}
