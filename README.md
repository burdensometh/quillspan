# QuillSpan

QuillSpan seals sampled telemetry into an immutable archive with independently decodable segments and a time directory. A point retains its clock, ordinal, local tick and complete binary64 representation. Two points can share a projected time. Each still has its own identity and physical position. Text interchange uses hexadecimal bits, including for finite numbers, signed zero, infinities and NaNs.

## Build and try it

Go 1.23 or later. The Go standard library supplies all runtime dependencies.

    go build -trimpath -o /tmp/quillspan ./cmd/quillspan
    /tmp/quillspan seal -segment 2 examples/clocks.csv /tmp/lot.qsp
    /tmp/quillspan info -pages /tmp/lot.qsp
    /tmp/quillspan query -from 0 -to 4 -order time /tmp/lot.qsp
    /tmp/quillspan verify /tmp/lot.qsp
    /tmp/quillspan measure -from 4 -to 4 -trials 3 /tmp/lot.qsp

Options precede file paths. Go tests and the public process smoke test run with `sh scripts/verify.sh` in a Linux verification environment that also has Python 3.

## Data model

Clock CSV rows are `clock,id,name,origin_ns,ns_per_tick`. Put them above all point rows. IDs are unique positive integers and names are unique UTF-8 strings. The stride in nanoseconds is a positive integer. Point rows are `point,clock_id,ordinal,tick,hex_bits`. Ticks and origin are signed 64-bit integers. The projection is `origin + tick * ns_per_tick`, evaluated exactly when the result lies in the signed 64-bit range. Ordinals are unsigned 64-bit integers, strictly ascending per clock. Ticks are nondecreasing per clock. A new hardware epoch is represented as a separate clock. The point key is the clock ID and ordinal. Flags accept clock names or IDs, with names taking precedence when both interpretations are possible.

Each segment has one clock, independent start anchors and bounded sample count. The time lane compresses local tick steps, the ordinal lane compresses identity gaps, and the value lane compresses changes in the complete bit pattern. `seal -compression raw` keeps all non-anchor fields fixed width. `fast` limits method selection to simple predictors. The default `balanced` also considers run and bit-window methods. The v1 and v2 archives share segment encodings. v1 has a flat directory and v2 looks up directory pages. Both versions can be written using `seal -format`.

## Reading and recovering

- `query` emits one JSON object per row on stdout and a JSON report on stderr. Time and ordinal windows are closed intervals. Physical order follows the archive. Time order uses projected time, then clock and ordinal. Identity order uses clock and ordinal. The report counts all matches inside that window, even if `-limit` reduces the emitted rows.
- `session` accepts one JSON window request per line and emits one reply on the same stream. A request can specify `id`, `from`, `to`, `clocks`, `ordinals`, `order`, `limit` and `physical`. It keeps the archive descriptor and opened root for the lifetime of the session. A reply can carry an error or partial data along with its coverage summary.
- `segment -offset N -row M` looks up one physical point. The query coordinates consist of the envelope byte offset, segment sequence number and zero-based row within the segment.
- `verify` reconstructs segments from the physical stream and cross-checks the directory. It reports per-lane compression, per-clock bounds, float classes and precise diagnostics where possible. A read can continue at a known segment boundary after a damaged body. When the boundary is lost, physical traversal reports the skipped region and looks for independently credible envelopes under a scan budget.
- `measure` holds one descriptor open and compares repeated indexed and physical windows. It matches the SHA-256 of the original bits, time, identity and physical position. Per-window byte and body counts are actual reads through that descriptor. Open-time reads appear separately. Timing depends on the host cache and scheduler.
- `export` creates importable point CSV. `repack` independently visits physical points and creates an archive with a new directory. Both can publish a recovered subset with `-allow-gaps`. A regular destination uses a same-directory staged file. An export sent to stdout can receive partial output before the final status is available. Repacking changes physical coordinates.
- `repack -lineage MAP.json` additionally writes a bidirectional provenance map (and embeds a copy as a lineage frame in the new archive). The map binds the exact source file by SHA-256 and per-clock content fingerprints, records the crop selection, and maps every retained point's identity and both physical positions. `-with-lineage` names the map `OUTPUT.lineage.json`; `-source-map`, `-lineage-path`, `-map` and `-provenance` are accepted flag aliases. The archive and map are staged together and published only after success, so a failed repack cannot leave a previous new archive or source map half-replaced.
- `trace` (`lineage`, `link`, `relink`, `provenance`, `map`, `origin` are aliases) resolves those maps in both directions and independently re-reads both archives. `trace DERIVED [SOURCE]` without a selector verifies every record; point lookups use `-new-offset/-new-row`, `-old-offset/-old-row`, the `segment`-style `-offset/-row` (defaulting to the new side), or `-clock ID|NAME -ordinal N` / `-key CLOCK:ORDINAL`, with `-direction new-to-old|old-to-new` (the old coordinate flags infer the direction). A retained point returns both sides' clock, ordinal, tick, projected time, hex bits and positions plus field-by-field checks. An old point outside the crop answers `outside-crop` with the reason and crop bounds. Passing a different archive with the same structure fails with `source-mismatch` and status 1. With no source argument the embedded map supplies the original-side witnesses while the new side is read live.
- `compare` compares rows by clock name and ordinal, and reports differences in local or common time and in exact bits. `fingerprint` generates one content digest per clock from a physical pass. Digests are independent of segment size and format revision. Compare and query sorting use bounded materialization. For a large export, physical order emits data as it is read.
- `nearest` finds one point on each side of an instant, inclusive. At the same time it uses the earliest identity in normal time order. `envelope` returns fixed-width buckets aligned to the starting instant. It preserves representative bit patterns and locations. Extrema exclude NaNs and consider negative zero before positive zero. `cadence` reports steps between observed selected points, including steps across segments. If the scan is incomplete its intervals describe the points recovered.

Process status is 0 for success, 1 for operation failure, 2 for usage, 3 for partial/uncertain results or a failed audit, and 4 for a completed comparison with differences. A damaged index can trigger a physical fallback. Index checks neither authenticate the archive nor establish the correctness of skipped data. Run `verify` when full integrity matters. CLI takes regular files as archives and assumes they are immutable while open.

## Lineage across repack and crop

After a crop or repack, the old `source` offsets and rows no longer name rows in the new file: segments are regrouped and cropped rows shift. The lineage map keeps the correspondence without trusting stale coordinates.

    quillspan seal -segment 2 -format 1 examples/clocks.csv old.qsp
    quillspan repack -segment 2 -format 2 -from 0 -to 4 \
        -lineage map.json old.qsp crop.qsp

The repack receipt's `lineage.records` is 5 for this window. Each map record carries the same identity on both sides and the two coordinate triples; for example clock `bench-a` ordinal 5 moves from old `(offset 90, segment 1, row 1)` to new `(offset 90, segment 1, row 0)` because the cropped ordinal 4 preceded it in that segment.

    # Recipient of crop.qsp: new coordinate -> original coordinate and witnesses
    quillspan trace -new-offset 90 -new-row 0 crop.qsp old.qsp
    # Owner of old.qsp: original coordinate -> new coordinate
    quillspan trace -old-offset 90 -old-row 1 crop.qsp old.qsp
    # Identity lookups: retained ordinal 9 matches; excluded ordinal 4 is outside the crop
    quillspan trace -direction old-to-new -clock bench-a -ordinal 9 crop.qsp old.qsp
    quillspan trace -direction old-to-new -clock bench-a -ordinal 4 crop.qsp old.qsp
    # Verify all mappings against live physical reads of both archives
    quillspan trace -all crop.qsp old.qsp

Every successful lookup JSON contains `new` and `old` rows shaped exactly like `query` rows (`clock`, `ordinal`, `tick`, `time`, `bits`, `class`, `source`) and a `checks` object proving the identities, fields and positions correspond. The source check records `catalog_match`, `file_match` (SHA-256 of the exact source file) and `content_match` (per-clock fingerprints equal to `fingerprint`). A structurally identical but wrong original makes all bindings fail and the command exits 1 with `status: "source-mismatch"` on stdout and a `lineage source mismatch rejected` diagnostic on stderr. The mapping is also embedded in `crop.qsp` as a role-5 frame, so `quillspan trace -new-offset ... crop.qsp` works with only the derived archive (the original-side values come from the record and the new side is decoded live). The standalone acceptance script `scripts/lineage_e2e.py --binary /tmp/quillspan` exercises these paths plus failure atomicity.

### Limits

The format permits 256 clocks, 32,768 segments, 4,096 samples per segment and 16 GiB per archive. Frames have role-specific bounds; the envelope alone allows a 4 MiB body. Lost-boundary reads have a configurable signature scan limit and a separate bounded confirmation budget. `-read-limit` caps bytes after open. Time/identity sorts and comparisons materialize up to 262,144 selected points. A session returns at most 4,096 rows per request. The binary format is documented in [FORMAT.md](FORMAT.md).
