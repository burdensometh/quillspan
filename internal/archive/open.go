package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"quillspan/internal/framing"
	"quillspan/internal/index"
	"quillspan/internal/lineage"
	"quillspan/internal/model"
)

type Archive struct {
	file        *os.File
	source      framing.Source
	head        framing.Header
	footer      framing.Footer
	footerOK    bool
	catalog     model.Catalog
	directory   index.Directory
	directoryOK bool
	lineage     *lineage.Document
	initial     []Issue
	openMetrics framing.Metrics
}

type Information struct {
	Revision        byte            `json:"revision"`
	Size            int64           `json:"bytes"`
	DataStart       int64           `json:"data_start"`
	DataEnd         int64           `json:"data_end,omitempty"`
	DirectoryOffset int64           `json:"directory_offset,omitempty"`
	DirectoryUsable bool            `json:"directory_usable"`
	FooterUsable    bool            `json:"footer_usable"`
	Segments        uint32          `json:"segments"`
	Clocks          []model.Clock   `json:"clocks"`
	Lineage         *LineageInfo    `json:"lineage,omitempty"`
	Issues          []Issue         `json:"issues,omitempty"`
	OpenWork        framing.Metrics `json:"open_work"`
}

// LineageInfo is the compact view of an embedded provenance document.
type LineageInfo struct {
	Kind         string `json:"kind"`
	Version      int    `json:"version"`
	Records      int    `json:"records"`
	SourceSHA256 string `json:"source_sha256,omitempty"`
	SourcePath   string `json:"source_path,omitempty"`
}

func Open(path string) (*Archive, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	stat, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		file.Close()
		return nil, errors.New("archive must be a regular file")
	}
	reader, err := OpenReader(file, stat.Size())
	if err != nil {
		file.Close()
		return nil, err
	}
	reader.file = file
	return reader, nil
}

func OpenReader(reader io.ReaderAt, size int64) (*Archive, error) {
	source, err := framing.NewSource(reader, size)
	if err != nil {
		return nil, err
	}
	session := source.Session(context.Background(), 0)
	head, clockBytes, err := session.Header(model.MaxCatalogBytes)
	if err != nil {
		return nil, err
	}
	clocks, err := model.DecodeCatalog(clockBytes)
	if err != nil {
		return nil, fmt.Errorf("clock catalog: %w", err)
	}
	a := &Archive{source: source, head: head, catalog: clocks}
	footer, err := session.Footer(head.DataStart(), head.Version)
	if err != nil {
		a.initial = append(a.initial, newIssue(size-framing.FooterBytes, 0, "footer", err, false))
	} else {
		a.footerOK = true
		a.footer = footer
		a.directory, err = index.Load(session, footer, head.DataStart(), size-framing.FooterBytes, clocks)
		if err != nil {
			a.initial = append(a.initial, newIssue(footer.Root, 0, "directory", err, false))
		} else {
			a.directoryOK = true
			a.loadLineage(session, size)
		}
	}
	a.openMetrics = session.Metrics()
	return a, nil
}

// loadLineage looks for an optional role-5 lineage frame immediately after the
// directory terminator and before the EOF footer. Absence is normal for
// archives written before the lineage feature.
func (a *Archive) loadLineage(session *framing.Session, size int64) {
	footerStart := size - framing.FooterBytes
	terminator, err := session.ReadFrameHeader(a.footer.Root, footerStart)
	if err != nil {
		return
	}
	trailerAt := a.footer.Root + terminator.Total()
	if trailerAt >= footerStart {
		return
	}
	header, err := session.ReadFrameHeader(trailerAt, footerStart)
	if err != nil || header.Kind != framing.RoleLineage || header.ID != 0 {
		return
	}
	body, err := session.Body(trailerAt, header, framing.RoleBodyLimit(framing.RoleLineage))
	if err != nil {
		a.initial = append(a.initial, newIssue(trailerAt, 0, "lineage", err, false))
		return
	}
	doc, err := lineage.DecodeFrame(body)
	if err != nil {
		a.initial = append(a.initial, newIssue(trailerAt, 0, "lineage", err, false))
		return
	}
	a.lineage = doc
}

// Lineage returns the embedded provenance document, or nil for an archive
// without a lineage frame.
func (a *Archive) Lineage() *lineage.Document { return a.lineage }

// FileIdentity returns the SHA-256 and size of the backing regular file. It
// returns ok=false for archives opened from an in-memory ReaderAt. Reads use
// ReadAt, so seeking to the start and restoring the offset does not affect
// archive sessions.
func (a *Archive) FileIdentity() (sha256Hex string, size int64, ok bool) {
	if a.file == nil {
		return "", 0, false
	}
	if _, err := a.file.Seek(0, io.SeekStart); err != nil {
		return "", 0, false
	}
	digest := sha256.New()
	n, err := io.Copy(digest, a.file)
	_, _ = a.file.Seek(0, io.SeekStart)
	if err != nil {
		return "", 0, false
	}
	return hex.EncodeToString(digest.Sum(nil)), n, true
}

// SourcePath returns the path used to open the backing file, when available.
func (a *Archive) SourcePath() string {
	if a.file == nil {
		return ""
	}
	return a.file.Name()
}

func (a *Archive) Close() error {
	if a.file == nil {
		return nil
	}
	return a.file.Close()
}

func (a *Archive) Catalog() model.Catalog {
	return a.catalog
}

func (a *Archive) Info() Information {
	info := Information{
		Revision: a.head.Version, Size: a.source.Size(), DataStart: a.head.DataStart(),
		DirectoryUsable: a.directoryOK, FooterUsable: a.footerOK,
		Clocks: a.catalog.Clocks(), OpenWork: a.openMetrics,
	}
	if a.footerOK {
		info.DataEnd = a.footer.DataEnd
		info.DirectoryOffset = a.footer.Root
		info.Segments = a.footer.Segments
	}
	if a.lineage != nil {
		info.Lineage = &LineageInfo{
			Kind: a.lineage.Kind, Version: a.lineage.Version, Records: len(a.lineage.Records),
			SourceSHA256: a.lineage.Source.SHA256, SourcePath: a.lineage.Source.Path,
		}
	}
	info.Issues = append([]Issue(nil), a.initial...)
	return info
}

func (a *Archive) Pages() []index.Page {
	return a.directory.Pages()
}
