package model

import (
	"bufio"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

const exchangeLineLimit = 4096

type Import struct {
	scanner *bufio.Scanner
	line    int
	catalog Catalog
	first   []string
	opened  bool
	failure error
}

func NewImport(input io.Reader) *Import {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 512), exchangeLineLimit)
	return &Import{scanner: scanner}
}

func (i *Import) read() ([]string, error) {
	for i.scanner.Scan() {
		i.line++
		s := strings.TrimSpace(i.scanner.Text())
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		reader := csv.NewReader(strings.NewReader(s))
		reader.FieldsPerRecord = -1
		row, err := reader.Read()
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i.line, err)
		}
		return row, nil
	}
	if err := i.scanner.Err(); err != nil {
		return nil, fmt.Errorf("line %d: %w", i.line+1, err)
	}
	return nil, io.EOF
}

func (i *Import) Catalog() (Catalog, error) {
	if i.opened {
		return i.catalog, i.failure
	}
	i.opened = true
	i.catalog, i.failure = i.readCatalog()
	return i.catalog, i.failure
}

func (i *Import) readCatalog() (Catalog, error) {
	clocks := make([]Clock, 0, 8)
	for {
		row, err := i.read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Catalog{}, err
		}
		if row[0] == "point" {
			i.first = row
			break
		}
		if row[0] != "clock" {
			return Catalog{}, fmt.Errorf("line %d: expected clock or point", i.line)
		}
		if len(clocks) == MaxClocks {
			return Catalog{}, fmt.Errorf("line %d: too many clocks", i.line)
		}
		clock, err := parseClock(row)
		if err != nil {
			return Catalog{}, fmt.Errorf("line %d: %w", i.line, err)
		}
		clocks = append(clocks, clock)
	}
	return NewCatalog(clocks)
}

func parseClock(row []string) (Clock, error) {
	if len(row) != 5 {
		return Clock{}, errors.New("clock row requires id, name, origin and step")
	}
	id, err := parseUnsigned(row[1], 32)
	if err != nil {
		return Clock{}, fmt.Errorf("clock id: %w", err)
	}
	origin, err := parseSigned(row[3])
	if err != nil {
		return Clock{}, fmt.Errorf("clock origin: %w", err)
	}
	step, err := parseUnsigned(row[4], 64)
	if err != nil {
		return Clock{}, fmt.Errorf("clock step: %w", err)
	}
	clock := Clock{ID: uint32(id), Name: row[2], Origin: origin, Step: step}
	return clock, clock.Validate()
}

func (i *Import) Next() (Sample, error) {
	if _, err := i.Catalog(); err != nil {
		return Sample{}, err
	}
	row := i.first
	i.first = nil
	if row == nil {
		var err error
		row, err = i.read()
		if err != nil {
			return Sample{}, err
		}
	}
	sample, err := parseSample(row)
	if err != nil {
		return Sample{}, fmt.Errorf("line %d: %w", i.line, err)
	}
	if _, ok := i.catalog.ByID(sample.Clock); !ok {
		return Sample{}, fmt.Errorf("line %d: unknown clock %d", i.line, sample.Clock)
	}
	return sample, nil
}

func parseSample(row []string) (Sample, error) {
	if len(row) != 5 || row[0] != "point" {
		return Sample{}, errors.New("expected point with clock, ordinal, tick and float bits")
	}
	id, err := parseUnsigned(row[1], 32)
	if err != nil {
		return Sample{}, fmt.Errorf("point clock: %w", err)
	}
	ordinal, err := parseUnsigned(row[2], 64)
	if err != nil {
		return Sample{}, fmt.Errorf("point ordinal: %w", err)
	}
	tick, err := parseSigned(row[3])
	if err != nil {
		return Sample{}, fmt.Errorf("point tick: %w", err)
	}
	value, err := ParseBits(row[4])
	if err != nil {
		return Sample{}, err
	}
	return Sample{Clock: uint32(id), Ordinal: ordinal, Tick: tick, Bits: value}, nil
}

func parseUnsigned(str string, bits int) (uint64, error) {
	return strconv.ParseUint(strings.TrimSpace(str), 10, bits)
}

func parseSigned(str string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(str), 10, 64)
}

type Export struct {
	writer *csv.Writer
}

func NewExport(output io.Writer, cat Catalog) (*Export, error) {
	w := csv.NewWriter(output)
	clocks := cat.Clocks()
	if len(clocks) == 0 {
		return nil, errors.New("cannot export an empty catalog")
	}
	for _, clock := range clocks {
		if err := w.Write([]string{
			"clock", strconv.FormatUint(uint64(clock.ID), 10), clock.Name,
			strconv.FormatInt(clock.Origin, 10), strconv.FormatUint(clock.Step, 10),
		}); err != nil {
			return nil, err
		}
	}
	return &Export{writer: w}, nil
}

func (e *Export) Point(s Sample) error {
	return e.writer.Write([]string{
		"point", strconv.FormatUint(uint64(s.Clock), 10),
		strconv.FormatUint(s.Ordinal, 10), strconv.FormatInt(s.Tick, 10), HexBits(s.Bits),
	})
}

func (e *Export) Close() error {
	e.writer.Flush()
	return e.writer.Error()
}

func ParseClocks(cat Catalog, terms []string) (map[uint32]struct{}, error) {
	ids := make(map[uint32]struct{})
	for _, term := range terms {
		for _, token := range strings.Split(term, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				return nil, errors.New("empty clock selector")
			}
			if clock, ok := cat.ByName(token); ok {
				ids[clock.ID] = struct{}{}
				continue
			}
			id, err := parseUnsigned(token, 32)
			if err != nil {
				return nil, fmt.Errorf("unknown clock %q", token)
			}
			if _, ok := cat.ByID(uint32(id)); !ok {
				return nil, fmt.Errorf("unknown clock %d", id)
			}
			ids[uint32(id)] = struct{}{}
		}
	}
	return ids, nil
}

func SelectCatalog(cat Catalog, clocks map[uint32]struct{}) (Catalog, error) {
	if len(clocks) == 0 {
		return cat, nil
	}
	selection := slices.DeleteFunc(cat.Clocks(), func(clock Clock) bool {
		_, keep := clocks[clock.ID]
		return !keep
	})
	if len(selection) != len(clocks) {
		return Catalog{}, errors.New("catalog does not contain all selected clocks")
	}
	return NewCatalog(selection)
}
