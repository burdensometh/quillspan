"""Process-level acceptance check for the QuillSpan lineage/provenance workflow.

Covers the E05 requirements:
  * repack/crop records bidirectional old<->new positions plus identity witnesses;
  * new->old and old->new lookups agree on clock, ordinal, time and raw bits;
  * points outside the crop are reported explicitly;
  * a wrong same-structure source archive is rejected;
  * a failed lineage repack never replaces an existing archive or map;
  * the embedded lineage frame works without the sidecar.
"""

import argparse
import hashlib
import json
import struct
import subprocess
from pathlib import Path
from tempfile import TemporaryDirectory


def run(binary, *args, expected=0, input_text=None):
    completed = subprocess.run(
        [binary, *map(str, args)], input=input_text,
        capture_output=True, encoding="utf-8", timeout=30, check=False,
    )
    assert completed.returncode == expected, (
        args, completed.returncode, completed.stdout, completed.stderr,
    )
    return completed


def json_out(completed):
    return json.loads(completed.stdout)


def sha256(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def crc32c(data: bytes) -> int:
    poly = 0x82F63B78
    table = []
    for i in range(256):
        c = i
        for _ in range(8):
            c = (c >> 1) ^ poly if c & 1 else c >> 1
        table.append(c & 0xFFFFFFFF)
    crc = 0xFFFFFFFF
    for byte in data:
        crc = table[(crc ^ byte) & 0xFF] ^ (crc >> 8)
    return crc ^ 0xFFFFFFFF


WRONG_CSV = """\
clock,1,bench-a,0,2
clock,2,bench-b,1,1
point,1,4,-1,1111111111111111
point,2,0,-3,7ff8000000000111
point,1,5,0,9000000000000000
point,2,1,-1,fff0000000000000
point,1,8,0,7ff0000000000000
point,2,2,3,7ff0000000000029
point,1,9,2,8000000000000001
point,2,3,4,3ff0000000000000
"""


def lineage_check(binary, root: Path, source_csv: Path):
    old = root / "old.qsp"
    crop = root / "crop.qsp"
    mapping = root / "map.json"

    run(binary, "seal", "-segment", 2, "-format", 1, source_csv, old)
    receipt = json_out(run(
        binary, "repack", "-segment", 2, "-format", 2,
        "-from", 0, "-to", 4, "-lineage", mapping, old, crop,
    ))
    assert receipt["published"] is True
    assert receipt["lineage"]["records"] == 5, receipt["lineage"]
    assert receipt["lineage"]["embedded"] is True

    doc = json.loads(mapping.read_text())
    assert doc["kind"] == "quillspan-lineage" and doc["version"] == 1
    assert doc["source"]["sha256"] == sha256(old)
    assert doc["source"]["catalog"][0]["Name"] == "bench-a"
    assert len(doc["source"]["fingerprints"]) == 2
    assert doc["crop"] == {"from": 0, "to": 4}
    records = doc["records"]
    assert all({"clock", "ordinal", "tick", "time", "bits", "old", "new"} <= set(r) for r in records)

    first = records[0]

    # New coordinate -> original location, with full correspondence.
    reply = json_out(run(
        binary, "trace", "-new-offset", first["new"]["offset"],
        "-new-row", first["new"]["row"], crop, old,
    ))
    assert reply["status"] == "matched" and reply["ok"] is True, reply
    assert reply["checks"]["all"] is True, reply["checks"]
    assert reply["old"]["source"] == first["old"]
    assert reply["new"]["source"] == first["new"]
    for field in ("clock", "ordinal", "tick", "time", "bits"):
        assert reply["new"][field] == reply["old"][field] == first[field], field
    assert reply["source"]["accepted"] is True

    # Original coordinate -> new location.
    back = json_out(run(
        binary, "trace", "-old-offset", first["old"]["offset"],
        "-old-row", first["old"]["row"], crop, old,
    ))
    assert back["status"] == "matched" and back["checks"]["all"] is True, back
    assert back["new"]["source"] == first["new"]
    assert back["old"]["source"] == first["old"]

    # Identity lookup by clock name and ordinal.
    ident = json_out(run(
        binary, "trace", "-direction", "old-to-new",
        "-clock", "bench-a", "-ordinal", first["ordinal"], crop, old,
    ))
    assert ident["status"] == "matched" and ident["checks"]["all"] is True, ident
    assert ident["new"]["source"] == first["new"]

    # A cropped-out point (clock 1 ordinal 4, projected time -2) must be
    # reported outside the crop using its original physical coordinate.
    rows = [json.loads(line) for line in run(binary, "query", "-order", "identity", old).stdout.splitlines()]
    excluded = next(r for r in rows if r["clock"] == 1 and r["ordinal"] == 4)
    outside = json_out(run(
        binary, "trace", "-old-offset", excluded["source"]["offset"],
        "-old-row", excluded["source"]["row"], crop, old,
    ))
    assert outside["status"] == "outside-crop", outside
    assert outside["old"]["ordinal"] == 4 and outside["old"]["time"] == -2
    assert "crop" in outside["reason"] or "before crop" in outside["reason"]

    # Full-document verification report.
    all_report = json_out(run(binary, "trace", "-all", crop, old))
    assert all_report["status"] == "verified", all_report["status"]
    assert all_report["summary"]["verified"] == 5 and all_report["summary"]["failed"] == 0

    # Embedded lineage works from a directory containing only the archives.
    embedded_dir = root / "embedded"
    embedded_dir.mkdir()
    (embedded_dir / "crop.qsp").write_bytes(crop.read_bytes())
    (embedded_dir / "old.qsp").write_bytes(old.read_bytes())
    embedded = json_out(run(
        binary, "lineage", "-new-offset", first["new"]["offset"],
        "-new-row", first["new"]["row"],
        embedded_dir / "crop.qsp", embedded_dir / "old.qsp",
    ))
    assert embedded["status"] == "matched" and embedded["checks"]["all"] is True, embedded

    # Wrong archive with the same clock structure must be explicitly rejected.
    wrong = root / "wrong.qsp"
    wrong_csv = root / "wrong.csv"
    wrong_csv.write_text(WRONG_CSV)
    run(binary, "seal", "-segment", 2, "-format", 1, wrong_csv, wrong)
    rejected = run(
        binary, "trace", "-map", mapping,
        "-new-offset", first["new"]["offset"], "-new-row", first["new"]["row"], crop, wrong,
        expected=1,
    )
    assert "mismatch" in rejected.stderr.lower(), rejected.stderr
    rejection = json.loads(rejected.stdout)
    assert rejection["status"] == "source-mismatch" and rejection["ok"] is False
    assert rejection["source"]["catalog_match"] is True
    assert rejection["source"]["file_match"] is False
    assert rejection["source"]["content_match"] is False

    # Atomicity: a failed repack must preserve the previous archive and map.
    keep_crop = root / "keep.qsp"
    keep_map = root / "keep.map.json"
    keep_crop.write_bytes(b"PREVIOUS-NEW-ARCHIVE")
    keep_map.write_text('{"kind":"quillspan-lineage"}')
    crop_hash, map_hash = sha256(keep_crop), sha256(keep_map)

    damaged = root / "damaged.qsp"
    data = bytearray(old.read_bytes())
    catalog_bytes = struct.unpack_from("<I", data, 12)[0]
    first_frame = 32 + catalog_bytes
    body_size = struct.unpack_from("<I", data, first_frame + 8)[0]
    body_start = first_frame + 32
    data[body_start + 52] = 254  # invalid time lane method
    struct.pack_into("<I", data, first_frame + 12, crc32c(bytes(data[body_start:body_start + body_size])))
    struct.pack_into("<I", data, first_frame + 28, crc32c(bytes(data[first_frame:first_frame + 28])))
    damaged.write_bytes(data)

    failed = run(
        binary, "repack", "-lineage", keep_map, damaged, keep_crop, expected=3,
    )
    failed_receipt = json.loads(failed.stdout)
    assert failed_receipt["published"] is False
    assert sha256(keep_crop) == crop_hash, "existing archive replaced on failure"
    assert sha256(keep_map) == map_hash, "existing lineage map replaced on failure"
    leftovers = [p.name for p in root.iterdir() if p.name.startswith(".quillspan-")]
    assert not leftovers, leftovers

    return {
        "status": "lineage e2e passed",
        "records": len(records),
        "directions": ["new-to-old", "old-to-new", "identity", "all", "embedded"],
        "rejection": "source-mismatch",
        "atomicity": "preserved",
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, required=True)
    args = parser.parse_args()
    source_csv = Path(__file__).resolve().parents[1] / "examples" / "clocks.csv"
    with TemporaryDirectory(prefix="quillspan-lineage-") as folder:
        result = lineage_check(args.binary.resolve(), Path(folder), source_csv)
    print(json.dumps(result, sort_keys=True))


if __name__ == "__main__":
    main()
