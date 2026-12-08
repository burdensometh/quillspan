# QuillSpan binary format

All integers are little-endian except bits within the optional value bitstream. Time field offsets are signed int64 bit patterns. CRC fields use CRC-32C (Castagnoli). There is no cross-segment entropy state. Unrecognised flags and padding in structural fixed fields must be zero; the entry flags word and the optional width-40 root clock-bound flags are the only defined flag fields (see Index payloads).

## Whole file

| Offset | Archive header (32 bytes) |
| --- | --- |
| 0 | 8 bytes ASCII QUILLSPN |
| 8 | version 1 or 2, one byte |
| 9 | reserved one byte |
| 10 | uint16 header bytes, 32 |
| 12 | uint32 catalog bytes |
| 16 | uint32 catalog CRC |
| 20 | eight reserved bytes |
| 28 | CRC of preceding 28 bytes |

Catalog bytes start immediately after the header. They contain a uint16 count followed by records in increasing clock ID order. A record includes uint32 ID, int64 epoch, uint64 step, uint8 UTF-8 name length and that many name bytes. The sample-frame region starts after the catalog.

| Offset | Frame envelope (32 bytes) |
| --- | --- |
| 0 | 4 bytes ASCII QSPF |
| 4 | one-byte role (data 1, flat 2, leaf 3, root 4) |
| 5 | envelope revision 1 |
| 6 | two reserved bytes |
| 8 | uint32 payload bytes |
| 12 | uint32 payload CRC |
| 16 | uint64 segment or page sequence (one-based), zero for the flat and root roles |
| 24 | four reserved bytes |
| 28 | CRC of preceding 28 bytes |

The payload follows the envelope. The envelope and payload checksums are independent. Archive data IDs start at 1, increasing by one each physical frame. The v1 sample region is followed by one flat frame. The v2 sample region is followed by zero or more leaf frames and one root frame. The root or flat frame touches the 48-byte EOF footer.

| Offset | EOF footer (48 bytes) |
| --- | --- |
| 0 | 8 bytes ASCII QSPANEND |
| 8 | archive version, one byte |
| 9 | seven reserved bytes |
| 16 | uint64 root or flat frame address |
| 24 | uint64 end address (exclusive) of sample region |
| 32 | uint64 full archive size |
| 40 | uint32 sample frame count |
| 44 | CRC of preceding 44 bytes |

## Sample payload

A 56-byte prefix declares bounds and three lane widths.

| Offset | Contents |
| --- | --- |
| 0 | uint32 clock ID |
| 4 | uint32 sample count |
| 8, 16 | first and last local ticks, int64 |
| 24, 32 | first and last ordinals, uint64 |
| 40, 44, 48 | time, ordinal and value lane byte sizes as uint32 |
| 52, 53, 54 | one-byte method ID for each lane |
| 55 | reserved zero byte |

Lanes are immediately adjacent in declared order with no padding between lanes. The prefix supplies row zero for time and ordinal. Unsigned varints use minimum-width base-128 representation (least significant group first).

- Time method 0 stores remaining absolute int64 ticks. Method 1 is one nonnegative delta varint per remaining row. Method 2 stores one delta varint repeated to fill the remaining rows. Method 3 stores the XOR of each delta with the preceding delta, starting from zero. Method 4 stores pairs of run count and delta varints, expanding to exactly the remaining rows. Deltas apply to the previous tick and may occupy the full unsigned range if the resulting signed tick remains representable.
- Ordinal method 0 stores remaining absolute uint64 ordinals. Method 1 stores a positive gap varint for each remaining row. Method 2 stores one positive gap varint repeated to fill the remaining rows. Reconstruction must end exactly at the declared last ordinal.
- Value method 0 stores one uint64 per row. Method 1 stores the single repeated uint64. Method 2 stores the initial uint64 followed by varints encoding successive XORs with the preceding representation. Method 3 stores the initial uint64 followed by a bitstream read from the most significant bit of each byte. A zero change bit repeats the preceding representation. A one change bit is followed by a bit indicating a new window (1) or reuse of the preceding window (0). A new window stores six bits for the leading-zero count and six bits for the payload width minus one. The trailing-zero count is implied by the two fields and the 64-bit word width. The fixed-width payload contains the XOR's significant bits. An XOR that defines a window has nonzero outer bits. Unused bits in the last byte are zero.

Stride methods for time and ordinal require more than one row. Bounds and lane lengths must describe exactly the reconstructed samples. Sample identity uses ordinal rather than comparing float values or ticks.

## Index payloads

A flat or leaf payload starts with a uint32 entry count, uint16 entry width 64, and uint16 reserved zero. Each entry consists of uint64 segment ID, uint64 envelope byte offset, uint32 frame bytes including envelope, uint32 clock ID, uint32 sample count, uint32 entry flags, two int64 projected time bounds, then two uint64 ordinal bounds. Bounds are inclusive. Entries follow the physical data layout contiguously.

The entry flags word at entry offset 28 replaces the original four reserved zero bytes; archives written by the original revision leave it zero and every sample then has a representable projected time. Defined bits are:

- bit 0 (`has-untimed`): the segment contains at least one sample whose projection `origin + tick*step` is outside the signed int64 range. Such a point is still encoded verbatim in the sample lanes (its int64 tick, ordinal and complete bits are unchanged) and is recovered by clock and ordinal.
- bit 1 (`all-untimed`): no sample in the segment projects. The two projected time bounds are then the canonical zero window and bit 0 is also set.

When bit 1 is clear, the two int64 time bounds are the inclusive minimum and maximum projected times of the segment's projectable rows (a segment may mix projectable and unprojectable rows; the unprojectable rows are contiguous around the projectable span because ticks are nondecreasing and the stride is positive). Unknown flag bits are rejected. Readers must accept flag zero from historical archives and must recompute projection per row after decoding; the flags only drive directory pruning.

v1 stores the entire entry list. v2 leaves store at most 64 entries each, full except for the final leaf. The v2 root starts with uint32 page count, uint16 descriptor width 40 and uint16 clock bound width. Original v2 roots use clock bound width 36; roots written with time-validity flags use width 40, appending one uint32 flags word to each 36-byte clock bound (same bit vocabulary, aggregated over the page's entries for that clock: bit 0 if any row is untimed, bit 1 only when every entry for the clock in the page is all-untimed). Readers accept both widths. Each page descriptor consists of uint64 envelope offset, uint32 frame bytes, uint16 entry count, uint16 count of clock bounds, uint64 first and end sample addresses (end exclusive), and uint64 first segment ID. The descriptor is followed by the clock bounds. Each clock bound consists of uint32 clock ID, two int64 inclusive projected time bounds and two uint64 inclusive ordinal bounds, plus the optional flags word at width 40. Bounds within a page are ordered by clock ID. Pages and their covered sample regions are contiguous. The root covers the whole data region in physical sequence.

A directory hit gives a candidate physical location. After decoding the selected segment, the reader independently checks its clock, position, sample count, ordinal bounds and projected endpoints against the entry. A physical traversal can establish extent even when the root cannot be used. A CRC distinguishes corruption from structural validity. It does not identify all out-of-band changes to an archive.
