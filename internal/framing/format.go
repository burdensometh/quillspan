package framing

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
)

const (
	HeaderBytes          = 32
	FrameBytes           = 32
	FooterBytes          = 48
	MaxBody              = 4 << 20
	MaxLineageBody       = 256 << 20
	MaxArchive     int64 = 16 << 30
	MaxSegments          = 32768
)

const (
	Legacy byte = 1
	Paged  byte = 2
)

const (
	RoleData    byte = 1
	RoleFlat    byte = 2
	RoleLeaf    byte = 3
	RoleRoot    byte = 4
	RoleLineage byte = 5
)

// RoleBodyLimit returns the maximum accepted payload size for a frame role.
// Lineage documents may carry one mapping per retained sample and are allowed
// a larger body than directory frames.
func RoleBodyLimit(role byte) uint32 {
	if role == RoleLineage {
		return MaxLineageBody
	}
	return MaxBody
}

var archiveMagic = [8]byte{'Q', 'U', 'I', 'L', 'L', 'S', 'P', 'N'}
var footerMagic = [8]byte{'Q', 'S', 'P', 'A', 'N', 'E', 'N', 'D'}
var frameMagic = [4]byte{'Q', 'S', 'P', 'F'}
var checksumTable = crc32.MakeTable(crc32.Castagnoli)
var le = binary.LittleEndian

func Checksum(data []byte) uint32 {
	return crc32.Checksum(data, checksumTable)
}

func Supports(version byte) bool {
	return version == Legacy || version == Paged
}

func RoleName(role byte) string {
	switch role {
	case RoleData:
		return "segment"
	case RoleFlat:
		return "flat-directory"
	case RoleLeaf:
		return "leaf"
	case RoleRoot:
		return "root"
	case RoleLineage:
		return "lineage"
	default:
		return "unknown"
	}
}

type Header struct {
	Version      byte
	CatalogBytes uint32
	CatalogCRC   uint32
}

func (h Header) DataStart() int64 {
	return HeaderBytes + int64(h.CatalogBytes)
}

func (h Header) Encode() []byte {
	data := make([]byte, HeaderBytes)
	copy(data, archiveMagic[:])
	data[8] = h.Version
	le.PutUint16(data[10:], HeaderBytes)
	le.PutUint32(data[12:], h.CatalogBytes)
	le.PutUint32(data[16:], h.CatalogCRC)
	le.PutUint32(data[28:], Checksum(data[:28]))
	return data
}

func DecodeHeader(data []byte, maxCatalog int) (Header, error) {
	if len(data) != HeaderBytes || string(data[:8]) != string(archiveMagic[:]) {
		return Header{}, errors.New("archive signature absent")
	}
	if Checksum(data[:28]) != le.Uint32(data[28:]) {
		return Header{}, errors.New("archive header checksum differs")
	}
	if !Supports(data[8]) {
		return Header{}, fmt.Errorf("unsupported archive revision %d", data[8])
	}
	if data[9] != 0 || le.Uint16(data[10:]) != HeaderBytes || le.Uint64(data[20:]) != 0 {
		return Header{}, errors.New("invalid archive header fields")
	}
	size := le.Uint32(data[12:])
	if size == 0 || uint64(size) > uint64(maxCatalog) {
		return Header{}, errors.New("clock catalog size exceeds limit")
	}
	return Header{Version: data[8], CatalogBytes: size, CatalogCRC: le.Uint32(data[16:])}, nil
}

type FrameHeader struct {
	Kind  byte
	ID    uint64
	Bytes uint32
	CRC   uint32
}

func (h FrameHeader) Total() int64 {
	return FrameBytes + int64(h.Bytes)
}

func (h FrameHeader) Encode() []byte {
	data := make([]byte, FrameBytes)
	copy(data, frameMagic[:])
	data[4] = h.Kind
	data[5] = 1
	le.PutUint32(data[8:], h.Bytes)
	le.PutUint32(data[12:], h.CRC)
	le.PutUint64(data[16:], h.ID)
	le.PutUint32(data[28:], Checksum(data[:28]))
	return data
}

func DecodeFrameHeader(data []byte) (FrameHeader, error) {
	if len(data) != FrameBytes || string(data[:4]) != string(frameMagic[:]) {
		return FrameHeader{}, errors.New("frame signature absent")
	}
	if Checksum(data[:28]) != le.Uint32(data[28:]) {
		return FrameHeader{}, errors.New("frame header checksum differs")
	}
	if data[4] < RoleData || data[4] > RoleLineage || data[5] != 1 ||
		le.Uint16(data[6:]) != 0 || le.Uint32(data[24:]) != 0 {
		return FrameHeader{}, errors.New("frame has unknown role, revision or flags")
	}
	h := FrameHeader{
		Kind: data[4], Bytes: le.Uint32(data[8:]), CRC: le.Uint32(data[12:]), ID: le.Uint64(data[16:]),
	}
	if h.Bytes == 0 || h.Bytes > RoleBodyLimit(h.Kind) {
		return FrameHeader{}, errors.New("frame body size exceeds limit")
	}
	if (h.Kind == RoleData || h.Kind == RoleLeaf) != (h.ID != 0) {
		return FrameHeader{}, errors.New("frame id inconsistent with role")
	}
	return h, nil
}

type Footer struct {
	Version      byte
	Root         int64
	DataEnd      int64
	ArchiveBytes int64
	Segments     uint32
}

func (f Footer) Encode() []byte {
	data := make([]byte, FooterBytes)
	copy(data, footerMagic[:])
	data[8] = f.Version
	le.PutUint64(data[16:], uint64(f.Root))
	le.PutUint64(data[24:], uint64(f.DataEnd))
	le.PutUint64(data[32:], uint64(f.ArchiveBytes))
	le.PutUint32(data[40:], f.Segments)
	le.PutUint32(data[44:], Checksum(data[:44]))
	return data
}

func DecodeFooter(data []byte, size, start int64, version byte) (Footer, error) {
	if len(data) != FooterBytes || string(data[:8]) != string(footerMagic[:]) {
		return Footer{}, errors.New("archive footer signature absent")
	}
	if Checksum(data[:44]) != le.Uint32(data[44:]) {
		return Footer{}, errors.New("archive footer checksum differs")
	}
	if data[8] != version || le.Uint32(data[9:]) != 0 || le.Uint16(data[13:]) != 0 || data[15] != 0 {
		return Footer{}, errors.New("footer revision or flags differ from header")
	}
	if le.Uint64(data[16:]) > math.MaxInt64 ||
		le.Uint64(data[24:]) > math.MaxInt64 ||
		le.Uint64(data[32:]) > math.MaxInt64 {
		return Footer{}, errors.New("footer address exceeds signed range")
	}
	f := Footer{
		Version: version, Root: int64(le.Uint64(data[16:])),
		DataEnd: int64(le.Uint64(data[24:])), ArchiveBytes: int64(le.Uint64(data[32:])),
		Segments: le.Uint32(data[40:]),
	}
	if f.ArchiveBytes != size || f.DataEnd < start || f.Root < f.DataEnd ||
		f.Root > size-FooterBytes-FrameBytes || f.Segments > MaxSegments {
		return Footer{}, errors.New("footer has inconsistent offsets or count")
	}
	if version == Legacy && f.Root != f.DataEnd {
		return Footer{}, errors.New("flat directory must follow sample data")
	}
	if (f.Segments == 0) != (f.DataEnd == start) {
		return Footer{}, errors.New("footer segment count disagrees with data size")
	}
	return f, nil
}
