package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"quillspan/internal/archive"
	"quillspan/internal/model"
	"quillspan/internal/query"
)

const (
	maxRequestBytes = 16 << 10
	maxResponseRows = 4096
)

type request struct {
	ID       string      `json:"id"`
	First    *int64      `json:"from,omitempty"`
	Last     *int64      `json:"to,omitempty"`
	Clocks   []string    `json:"clocks,omitempty"`
	Ordinals string      `json:"ordinals,omitempty"`
	Physical bool        `json:"physical,omitempty"`
	Order    query.Order `json:"order,omitempty"`
	Limit    *int        `json:"limit,omitempty"`
	// Cursor is a pointer so an explicit empty string (start a resumable
	// sequence) is distinguishable from the field being omitted (one-shot read).
	Cursor *string `json:"cursor,omitempty"`
}

type response struct {
	ID         string        `json:"id"`
	Error      string        `json:"error,omitempty"`
	Result     *query.Report `json:"result,omitempty"`
	Rows       []query.Row   `json:"rows,omitempty"`
	Done       bool          `json:"done,omitempty"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

func (a application) session(ctx context.Context, args []string) (int, error) {
	f := a.flags("session", "[flags] ARCHIVE")
	windowBytes := f.Uint64("read-limit", 0, "maximum bytes read per request after open")
	rows := f.Int("rows", 1024, "default maximum rows to include, up to 4096")
	if err := parse(f, args, 1); err != nil {
		return exitUsage, err
	}
	if *rows < 1 || *rows > maxResponseRows {
		return exitUsage, fmt.Errorf("session rows must be between 1 and %d", maxResponseRows)
	}
	opened, err := archive.Open(f.Arg(0))
	if err != nil {
		return 0, err
	}
	defer opened.Close()
	scanner := bufio.NewScanner(a.in)
	scanner.Buffer(make([]byte, 1024), maxRequestBytes)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		req, err := parseRequest(scanner.Bytes())
		if err != nil {
			if err := writeJSON(a.out, response{ID: req.ID, Error: err.Error()}); err != nil {
				return 0, err
			}
			continue
		}
		out := serve(ctx, opened, req, *rows, *windowBytes)
		if err := writeJSON(a.out, out); err != nil {
			return 0, err
		}
	}
	return 0, scanner.Err()
}

func parseRequest(line []byte) (request, error) {
	var req request
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		return req, err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return req, errors.New("expected one JSON object on the line")
	}
	if len(req.ID) == 0 || len(req.ID) > 128 {
		return req, errors.New("request requires an id of 1 to 128 bytes")
	}
	return req, nil
}

func (req request) selection(cat model.Catalog, rows int, readLimit uint64) (query.Selection, error) {
	opts := archive.DefaultOptions()
	opts.Physical = req.Physical
	opts.ReadLimit = readLimit
	if req.First != nil {
		opts.Filter.Window.First = *req.First
	}
	if req.Last != nil {
		opts.Filter.Window.Last = *req.Last
	}
	var err error
	if len(req.Clocks) > 0 {
		opts.Filter.Clocks, err = model.ParseClocks(cat, req.Clocks)
		if err != nil {
			return query.Selection{}, err
		}
	}
	if req.Ordinals != "" {
		ord, err := parseOrdinals(req.Ordinals)
		if err != nil {
			return query.Selection{}, err
		}
		opts.Filter.Ordinals = &ord
	}
	if req.Limit != nil {
		if *req.Limit < 1 || *req.Limit > maxResponseRows {
			return query.Selection{}, errors.New("request row limit outside session bounds")
		}
		rows = *req.Limit
	}
	order := req.Order
	if order == "" {
		order = query.Physical
	}
	return query.Selection{Options: opts, Order: order, Limit: rows}, nil
}

func serve(ctx context.Context, a *archive.Archive, req request, rows int, budget uint64) response {
	out := response{ID: req.ID}
	sel, err := req.selection(a.Catalog(), rows, budget)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if req.Cursor != nil {
		return servePage(ctx, a, req, sel, out)
	}
	report, err := query.Read(ctx, a, sel, func(p model.Point) error {
		out.Rows = append(out.Rows, query.NewRow(p))
		return nil
	})
	out.Result = &report
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Done = true
	return out
}

func servePage(ctx context.Context, a *archive.Archive, req request, sel query.Selection, out response) response {
	page, err := query.Page(ctx, a, sel, *req.Cursor, func(p model.Point) error {
		out.Rows = append(out.Rows, query.NewRow(p))
		return nil
	})
	report := page.Report
	out.Result = &report
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Done = page.Done
	out.NextCursor = page.NextCursor
	return out
}
