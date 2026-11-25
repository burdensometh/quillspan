package archive

import (
	"context"
	"errors"
	"fmt"
	"io"

	"quillspan/internal/model"
)

var ErrIncomplete = errors.New("operation encountered unreadable or uncertain sample data")

type RepackOptions struct {
	Selection         Options
	Write             WriteOptions
	AllowGaps         bool
	UseSelectedClocks bool
}

type RepackReceipt struct {
	Read      Result       `json:"read"`
	Write     WriteReceipt `json:"write"`
	Published bool         `json:"published"`
}

func (a *Archive) Repack(ctx context.Context, target string, options RepackOptions) (RepackReceipt, error) {
	var receipt RepackReceipt
	if err := a.CheckDestination(target); err != nil {
		return receipt, err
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
	err := Atomic(target, func(writer io.Writer) error {
		created, err := NewWriter(writer, cat, options.Write)
		if err != nil {
			return err
		}
		receipt.Read, err = a.Visit(ctx, options.Selection, func(s Segment) error {
			for _, p := range s.Points {
				if err := created.Add(p.Sample); err != nil {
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
	})
	receipt.Published = err == nil
	return receipt, err
}
