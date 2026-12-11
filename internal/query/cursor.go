package query

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"quillspan/internal/archive"
	"quillspan/internal/model"
)

// CursorVersion is the credential payload revision. Bumping it invalidates
// credentials produced by an older layout.
const CursorVersion = 1

const (
	cursorKeyPrefix = "quillspan.cursor.v1."
	// maxCursorBytes bounds a credential well inside the 16 KiB session request
	// limit. The payload's only size-varying part is the consumed-segment list,
	// which holds just the same-instant boundary segments the directory cannot
	// prove past the cursor; earlier segments are pruned from it.
	maxCursorBytes = 8 << 10
)

// cursorPosition is the strict total-order location of the last emitted
// point. Every field participates in tie breaking, including the physical
// origin, so two points sharing a projected nanosecond never collapse.
type cursorPosition struct {
	Time    int64  `json:"time"`
	Clock   uint32 `json:"clock"`
	Ordinal uint64 `json:"ordinal"`
	Offset  int64  `json:"offset"`
	Segment uint64 `json:"segment"`
	Row     uint32 `json:"row"`
}

// cursorPayload is the self-contained resume credential. It binds one order,
// one filter and one concrete archive, and carries the position to continue
// after. It holds no server-side state, so it survives process restarts.
type cursorPayload struct {
	Version int             `json:"version"`
	Order   Order           `json:"order"`
	Archive archiveIdentity `json:"archive"`
	Filter  string          `json:"filter"`
	Last    cursorPosition  `json:"last"`
	// Consumed holds the directory segment IDs fully emitted by the batch that
	// produced this credential, even when they share the cursor's instant.
	// The list is bounded by the segments one small batch can touch.
	Consumed []uint64 `json:"consumed,omitempty"`
}

type archiveIdentity struct {
	Revision      byte   `json:"revision"`
	Size          int64  `json:"size"`
	DataStart     int64  `json:"data_start"`
	DataEnd       int64  `json:"data_end"`
	Root          int64  `json:"directory_offset"`
	Segments      uint32 `json:"segments"`
	CatalogDigest string `json:"catalog_digest"`
}

func identityOf(id archive.Identity) archiveIdentity {
	return archiveIdentity(id)
}

// Cursor is the opaque credential exchanged between batches.
type Cursor struct {
	payload cursorPayload
	token   string
}

// Encode renders the credential as a tamper-evident, URL-safe token.
func (c Cursor) Encode() string {
	return c.token
}

// IsZero reports whether no credential is present.
func (c Cursor) IsZero() bool {
	return c.token == ""
}

func positionOf(p model.Point) cursorPosition {
	return cursorPosition{
		Time:    p.Time,
		Clock:   p.Clock,
		Ordinal: p.Ordinal,
		Offset:  p.Source.Offset,
		Segment: p.Source.Segment,
		Row:     p.Source.Row,
	}
}

// filterFingerprint is a stable digest of every field that changes the set of
// selected points. A credential only matches the request whose filter hashes
// to the same value.
func filterFingerprint(f model.Filter) string {
	h := sha256.New()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(f.Window.First))
	h.Write(buf[:])
	binary.LittleEndian.PutUint64(buf[:], uint64(f.Window.Last))
	h.Write(buf[:])
	clockIDs := make([]uint32, 0, len(f.Clocks))
	for id := range f.Clocks {
		clockIDs = append(clockIDs, id)
	}
	slices.Sort(clockIDs)
	var four [4]byte
	for _, id := range clockIDs {
		binary.LittleEndian.PutUint32(four[:], id)
		h.Write(four[:])
	}
	if f.Ordinals == nil {
		h.Write([]byte{0})
	} else {
		h.Write([]byte{1})
		binary.LittleEndian.PutUint64(buf[:], f.Ordinals.First)
		h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], f.Ordinals.Last)
		h.Write(buf[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sign derives an authentication tag over the encoded payload. The key is
// derived deterministically from the archive binding and an application
// constant, so verification needs no stored secret and still rejects any
// edited payload or one presented against a different archive.
func cursorMAC(encoded []byte, id archiveIdentity) []byte {
	mac := hmac.New(sha256.New, cursorKey(id))
	mac.Write(encoded)
	return mac.Sum(nil)
}

func cursorKey(id archiveIdentity) []byte {
	key := make([]byte, 0, len(cursorKeyPrefix)+8+64)
	key = append(key, cursorKeyPrefix...)
	var buf [8]byte
	binary.LittleEndian.AppendUint64(buf[:0], uint64(id.Size))
	key = binary.LittleEndian.AppendUint64(key, uint64(id.Size))
	key = binary.LittleEndian.AppendUint64(key, uint64(id.DataStart))
	key = binary.LittleEndian.AppendUint64(key, uint64(id.Root))
	key = append(key, id.CatalogDigest...)
	return key
}

// encodeCursor builds a credential for continuing after last.
func encodeCursor(order Order, id archive.Identity, filter model.Filter, last cursorPosition, consumed []uint64) (Cursor, error) {
	payload := cursorPayload{
		Version:  CursorVersion,
		Order:    order,
		Archive:  identityOf(id),
		Filter:   filterFingerprint(filter),
		Last:     last,
		Consumed: append([]uint64(nil), consumed...),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Cursor{}, err
	}
	tag := cursorMAC(raw, payload.Archive)
	token := base64.RawURLEncoding.EncodeToString(raw) + "." +
		base64.RawURLEncoding.EncodeToString(tag)
	return Cursor{payload: payload, token: token}, nil
}

var errBadCursor = errors.New("invalid or tampered resume cursor")

// decodeCursor parses and authenticates a credential, then confirms it is
// valid for the supplied archive, order and filter.
func decodeCursor(token string, id archive.Identity, order Order, filter model.Filter) (Cursor, error) {
	if len(token) == 0 || len(token) > maxCursorBytes {
		return Cursor{}, errBadCursor
	}
	dot := -1
	for i := len(token) - 1; i >= 0; i-- {
		if token[i] == '.' {
			dot = i
			break
		}
	}
	if dot <= 0 {
		return Cursor{}, errBadCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(token[:dot])
	if err != nil {
		return Cursor{}, errBadCursor
	}
	tag, err := base64.RawURLEncoding.DecodeString(token[dot+1:])
	if err != nil {
		return Cursor{}, errBadCursor
	}
	var payload cursorPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Cursor{}, errBadCursor
	}
	// Re-marshal the parsed payload to the canonical compact encoding before
	// authenticating, so the tag is independent of incidental JSON spacing.
	canonical, err := json.Marshal(payload)
	if err != nil {
		return Cursor{}, errBadCursor
	}
	want := cursorMAC(canonical, payload.Archive)
	if len(tag) != len(want) || subtle.ConstantTimeCompare(tag, want) != 1 {
		return Cursor{}, errBadCursor
	}
	if payload.Version != CursorVersion {
		return Cursor{}, fmt.Errorf("%w: unsupported credential version", errBadCursor)
	}
	if payload.Archive != identityOf(id) {
		return Cursor{}, errors.New("resume cursor was issued for a different archive")
	}
	if payload.Order != order {
		return Cursor{}, errors.New("resume cursor was issued for a different order")
	}
	if payload.Filter != filterFingerprint(filter) {
		return Cursor{}, errors.New("resume cursor was issued for different selection criteria")
	}
	return Cursor{payload: payload, token: token}, nil
}
