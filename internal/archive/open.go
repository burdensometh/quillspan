package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"quillspan/internal/framing"
	"quillspan/internal/index"
	"quillspan/internal/model"
)

type Archive struct {
	path        string
	file        *os.File
	source      framing.Source
	head        framing.Header
	footer      framing.Footer
	footerOK    bool
	catalog     model.Catalog
	directory   index.Directory
	directoryOK bool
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
	Issues          []Issue         `json:"issues,omitempty"`
	OpenWork        framing.Metrics `json:"open_work"`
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
	reader.path = path
	return reader, nil
}

// Path returns the filesystem path of an archive opened with Open, or empty
// for an in-memory reader opened through OpenReader.
func (a *Archive) Path() string {
	return a.path
}

// SetPath records the filesystem location used to resolve a bit-index sidecar.
// It is intended for callers that built an archive via OpenReader but still
// keep a corresponding file on disk.
func (a *Archive) SetPath(path string) {
	a.path = path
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
		}
	}
	a.openMetrics = session.Metrics()
	return a, nil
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
	info.Issues = append([]Issue(nil), a.initial...)
	return info
}

func (a *Archive) Pages() []index.Page {
	return a.directory.Pages()
}
