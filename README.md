# QuillSpan

QuillSpan seals sampled telemetry into an immutable archive with independently decodable segments and a time directory. A point retains its clock, ordinal, local tick and complete binary64 representation. Two points can share a projected time. Each still has its own identity and physical position. Text interchange uses hexadecimal bits, including for finite numbers, signed zero, infinities and NaNs. When `origin + tick * ns_per_tick` does not fit signed int64, the point is still sealed verbatim: it has no usable common time (its JSON `time` is `null` with `time_valid: false`), stays recoverable by clock and ordinal, and is simply absent from common-time windows while the projectable points in the same segment remain queryable. Archives written by older releases keep reading unchanged.

## Build and try it

Go 1.23 or later. The Go standard library supplies all runtime dependencies.

    go build -trimpath -o /tmp/quillspan ./cmd/quillspan
    /tmp/quillspan seal -segment 2 examples/clocks.csv /tmp/lot.qsp
    /tmp/quillspan info -pages /tmp/lot.qsp
    /tmp/quillspan query -from 0 -to 4 -order time /tmp/lot.qsp
    /tmp/quillspan verify /tmp/lot.qsp
    /tmp/quillspan measure -from 4 -to 4 -trials 3 /tmp/lot.qsp

Options precede file paths. Go tests and the public process smoke test run with `sh scripts/verify.sh` in a Linux verification environment that also has Python 3.

The shipped `examples/overflow.csv` exercises the overflow case:

    /tmp/quillspan seal -segment 3 examples/overflow.csv /tmp/overflow.qsp
    /tmp/quillspan query -order identity /tmp/overflow.qsp
    /tmp/quillspan query -clock wide-a -ordinals 11:13 /tmp/overflow.qsp
    /tmp/quillspan query -from 9223372036854774000 -to 9223372036854775807 /tmp/overflow.qsp

The seal receipt reports `untimed_samples: 3`; the identity and ordinal queries return the three overflowing rows with `"time": null, "time_valid": false` and their original tick and hex bits; the common-time window returns only the projectable `wide-a` ordinal 10 (the same segment's other rows are not lost), while `-clock bench-b -from 0 -to 2` still returns that clock's three points.

## Data model

Clock CSV rows are `clock,id,name,origin_ns,ns_per_tick`. Put them above all point rows. IDs are unique positive integers and names are unique UTF-8 strings. The stride in nanoseconds is a positive integer. Point rows are `point,clock_id,ordinal,tick,hex_bits`. Ticks and origin are signed 64-bit integers. The projection is `origin + tick * ns_per_tick`, evaluated exactly when the result lies in the signed 64-bit range; if it overflows, the sample is accepted anyway and stored with its local tick, ordinal and bits, marked as having no usable common time. The seal receipt reports `untimed_samples`. Ordinals are unsigned 64-bit integers, strictly ascending per clock. Ticks are nondecreasing per clock. A new hardware epoch is represented as a separate clock. The point key is the clock ID and ordinal. Flags accept clock names or IDs, with names taking precedence when both interpretations are possible.

Each segment has one clock, independent start anchors and bounded sample count. The time lane compresses local tick steps, the ordinal lane compresses identity gaps, and the value lane compresses changes in the complete bit pattern. `seal -compression raw` keeps all non-anchor fields fixed width. `fast` limits method selection to simple predictors. The default `balanced` also considers run and bit-window methods. The v1 and v2 archives share segment encodings. v1 has a flat directory and v2 looks up directory pages. Both versions can be written using `seal -format`.

## Reading and recovering

- `query` emits one JSON object per row on stdout and a JSON report on stderr. Time and ordinal windows are closed intervals. Physical order follows the archive. Time order uses projected time, then clock and ordinal; points without a common time sort after all timed points. Identity order uses clock and ordinal. The report counts all matches inside that window, even if `-limit` reduces the emitted rows. A row's `time` is the projected nanosecond or JSON `null` with `time_valid: false` when the projection overflows; its `tick` and hex `bits` remain the original local values. A query without `-from`/`-to` (including `-order identity`, `-clock` and `-ordinals` recoveries) does not constrain the time axis and returns untimed points too; any explicit time window excludes untimed points while still selecting the same segment and returning every projectable row that matches. The `-physical` path applies identical filtering, so indexed and physical results agree.
- `session` accepts one JSON window request per line and emits one reply on the same stream. A request can specify `id`, `from`, `to`, `clocks`, `ordinals`, `order`, `limit` and `physical`. It keeps the archive descriptor and opened root for the lifetime of the session. Omitting both `from` and `to` leaves the time axis unconstrained, so untimed points are included; supplying either endpoint applies the strict common-time window. A reply can carry an error or partial data along with its coverage summary.
- `segment -offset N -row M` looks up one physical point. The query coordinates consist of the envelope byte offset, segment sequence number and zero-based row within the segment.
- `verify` reconstructs segments from the physical stream and cross-checks the directory. It reports per-lane compression, per-clock bounds, float classes and precise diagnostics where possible, plus `untimed_samples` and `untimed_segments` totals and per-clock `untimed_samples` for points whose common-time projection overflows. A read can continue at a known segment boundary after a damaged body. When the boundary is lost, physical traversal reports the skipped region and looks for independently credible envelopes under a scan budget.
- `measure` holds one descriptor open and compares repeated indexed and physical windows. It matches the SHA-256 of the original bits, time, identity and physical position. Per-window byte and body counts are actual reads through that descriptor. Open-time reads appear separately. Timing depends on the host cache and scheduler.
- `export` creates importable point CSV. `repack` independently visits physical points and creates an archive with a new directory. Both can publish a recovered subset with `-allow-gaps`. A regular destination uses a same-directory staged file. An export sent to stdout can receive partial output before the final status is available. Repacking changes physical coordinates.
- `compare` compares rows by clock name and ordinal, and reports differences in local or common time and in exact bits. `fingerprint` generates one content digest per clock from a physical pass. Digests are independent of segment size and format revision. Compare and query sorting use bounded materialization. For a large export, physical order emits data as it is read.
- `nearest` finds one point on each side of an instant, inclusive. At the same time it uses the earliest identity in normal time order. `envelope` returns fixed-width buckets aligned to the starting instant. It preserves representative bit patterns and locations. Extrema exclude NaNs and consider negative zero before positive zero. `cadence` reports steps between observed selected points, including steps across segments. If the scan is incomplete its intervals describe the points recovered.

Process status is 0 for success, 1 for operation failure, 2 for usage, 3 for partial/uncertain results or a failed audit, and 4 for a completed comparison with differences. A damaged index can trigger a physical fallback. Index checks neither authenticate the archive nor establish the correctness of skipped data. Run `verify` when full integrity matters. CLI takes regular files as archives and assumes they are immutable while open.

### Limits

The format permits 256 clocks, 32,768 segments, 4,096 samples per segment and 16 GiB per archive. Frames have role-specific bounds; the envelope alone allows a 4 MiB body. Lost-boundary reads have a configurable signature scan limit and a separate bounded confirmation budget. `-read-limit` caps bytes after open. Time/identity sorts and comparisons materialize up to 262,144 selected points. A session returns at most 4,096 rows per request. The binary format is documented in [FORMAT.md](FORMAT.md).
