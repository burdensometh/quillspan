package model

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxClocks       = 256
	MaxClockName    = 96
	MaxCatalogBytes = 2 + MaxClocks*(21+MaxClockName)
)

var ErrClockRange = errors.New("projected time falls outside int64")

type Clock struct {
	ID     uint32
	Name   string
	Origin int64
	Step   uint64
}

func (c Clock) Validate() error {
	if c.ID == 0 {
		return errors.New("clock zero is reserved")
	}
	if c.Step == 0 || c.Step > math.MaxInt64 {
		return fmt.Errorf("clock %d has invalid nanoseconds per tick", c.ID)
	}
	if len(c.Name) == 0 || len(c.Name) > MaxClockName || !utf8.ValidString(c.Name) {
		return fmt.Errorf("clock %d has invalid name length or encoding", c.ID)
	}
	if strings.IndexFunc(c.Name, unicode.IsControl) >= 0 {
		return fmt.Errorf("clock %d has a control character in its name", c.ID)
	}
	return nil
}

// Project evaluates Origin + tick*Step on the full representable result domain.
func (c Clock) Project(tick int64) (int64, error) {
	if c.Step == 0 || c.Step > math.MaxInt64 {
		return 0, ErrClockRange
	}
	if tick >= 0 {
		room := uint64(math.MaxInt64) - uint64(c.Origin)
		if uint64(tick) > room/c.Step {
			return 0, ErrClockRange
		}
		return int64(uint64(c.Origin) + uint64(tick)*c.Step), nil
	}
	bottom := int64(math.MinInt64)
	room := uint64(c.Origin) - uint64(bottom)
	magnitude := -uint64(tick)
	if magnitude > room/c.Step {
		return 0, ErrClockRange
	}
	return int64(uint64(c.Origin) - magnitude*c.Step), nil
}

// ProjectSpan projects every sample tick and returns the inclusive bounds of
// the points that have a representable common time. Untimed points (projection
// outside int64) are counted separately and never contribute to the window.
// The window is the canonical zero Window when no sample projects.
func (c Clock) ProjectSpan(samples []Sample) (window Window, timed, untimed int) {
	var first, last int64
	for _, sample := range samples {
		projected, err := c.Project(sample.Tick)
		if err != nil {
			untimed++
			continue
		}
		if timed == 0 {
			first, last = projected, projected
		} else {
			first = min(first, projected)
			last = max(last, projected)
		}
		timed++
	}
	return Window{First: first, Last: last}, timed, untimed
}

type Catalog struct {
	ordered []Clock
	byID    map[uint32]Clock
	byName  map[string]Clock
}

func NewCatalog(clocks []Clock) (Catalog, error) {
	if len(clocks) == 0 || len(clocks) > MaxClocks {
		return Catalog{}, fmt.Errorf("expected 1 to %d clocks", MaxClocks)
	}
	cat := Catalog{
		ordered: slices.Clone(clocks),
		byID:    make(map[uint32]Clock, len(clocks)),
		byName:  make(map[string]Clock, len(clocks)),
	}
	slices.SortFunc(cat.ordered, func(a, b Clock) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})
	for _, clock := range cat.ordered {
		if err := clock.Validate(); err != nil {
			return Catalog{}, err
		}
		if _, ok := cat.byID[clock.ID]; ok {
			return Catalog{}, fmt.Errorf("duplicate clock id %d", clock.ID)
		}
		if _, ok := cat.byName[clock.Name]; ok {
			return Catalog{}, fmt.Errorf("duplicate clock name %q", clock.Name)
		}
		cat.byID[clock.ID] = clock
		cat.byName[clock.Name] = clock
	}
	return cat, nil
}

func (c Catalog) Clocks() []Clock {
	return slices.Clone(c.ordered)
}

func (c Catalog) ByID(id uint32) (Clock, bool) {
	clock, ok := c.byID[id]
	return clock, ok
}

func (c Catalog) ByName(name string) (Clock, bool) {
	clock, ok := c.byName[name]
	return clock, ok
}

func (c Catalog) Encode() []byte {
	data := binary.LittleEndian.AppendUint16(nil, uint16(len(c.ordered)))
	for _, clock := range c.ordered {
		data = binary.LittleEndian.AppendUint32(data, clock.ID)
		data = binary.LittleEndian.AppendUint64(data, uint64(clock.Origin))
		data = binary.LittleEndian.AppendUint64(data, clock.Step)
		data = append(data, byte(len(clock.Name)))
		data = append(data, clock.Name...)
	}
	return data
}

func DecodeCatalog(data []byte) (Catalog, error) {
	if len(data) < 2 || len(data) > MaxCatalogBytes {
		return Catalog{}, errors.New("invalid clock catalog length")
	}
	count := int(binary.LittleEndian.Uint16(data))
	if count == 0 || count > MaxClocks {
		return Catalog{}, errors.New("invalid clock count")
	}
	clocks := make([]Clock, 0, count)
	data = data[2:]
	last := uint32(0)
	for i := 0; i < count; i++ {
		if len(data) < 21 {
			return Catalog{}, fmt.Errorf("short clock record %d", i)
		}
		width := int(data[20])
		if width > MaxClockName || len(data)-21 < width {
			return Catalog{}, fmt.Errorf("short or overlong clock name in record %d", i)
		}
		id := binary.LittleEndian.Uint32(data)
		if id <= last {
			return Catalog{}, fmt.Errorf("clock ids out of order at record %d", i)
		}
		last = id
		clocks = append(clocks, Clock{
			ID:     id,
			Origin: int64(binary.LittleEndian.Uint64(data[4:])),
			Step:   binary.LittleEndian.Uint64(data[12:]),
			Name:   string(data[21 : 21+width]),
		})
		data = data[21+width:]
	}
	if len(data) != 0 {
		return Catalog{}, errors.New("trailing bytes in clock catalog")
	}
	return NewCatalog(clocks)
}
