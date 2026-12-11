package archive_test

import (
	"os"
	"testing"

	"quillspan/internal/framing"
)

func writeWholeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o600)
}

func locateDataStart(t *testing.T, data []byte) int64 {
	t.Helper()
	// Archive header is 32 bytes followed by the catalog; the data start is
	// header bytes plus the catalog length stored at header offset 12.
	catalogBytes := int64(uint32(data[12]) | uint32(data[13])<<8 | uint32(data[14])<<16 | uint32(data[15])<<24)
	return framing.HeaderBytes + catalogBytes
}

// markerOffset walks data envelopes from the data start to the given segment id.
func markerOffset(t *testing.T, data []byte, start int64, segment uint64) int64 {
	t.Helper()
	at := start
	for id := uint64(1); id <= segment; id++ {
		if id == segment {
			return at
		}
		bodyBytes := uint32(data[at+8]) | uint32(data[at+9])<<8 | uint32(data[at+10])<<16 | uint32(data[at+11])<<24
		at += framing.FrameBytes + int64(bodyBytes)
	}
	t.Fatalf("segment %d not found", segment)
	return 0
}
