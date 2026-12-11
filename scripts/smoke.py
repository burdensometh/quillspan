"""Process-level smoke check for the documented archive workflows."""

import argparse
import json
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory


EXPECTED = [
    (1, 4, -1, -2, "0000000000000000"),
    (1, 5, 0, 0, "8000000000000000"),
    (1, 8, 0, 0, "7ff0000000000000"),
    (1, 9, 2, 4, "8000000000000001"),
    (2, 0, -3, -2, "7ff8000000000111"),
    (2, 1, -1, 0, "fff0000000000000"),
    (2, 2, 3, 4, "7ff0000000000029"),
    (2, 3, 4, 5, "3ff0000000000000"),
]


def run(binary, *args, expected=0, input_text=None):
    completed = subprocess.run(
        [binary, *map(str, args)], input=input_text,
        capture_output=True, encoding="utf-8", timeout=20, check=False,
    )
    assert completed.returncode == expected, (args, completed.returncode, completed.stdout, completed.stderr)
    return completed


def rows(output):
    return [json.loads(line) for line in output.splitlines()]


def as_key(row):
    return tuple(row[name] for name in ["clock", "ordinal", "tick", "time", "bits"])


def envelope_split_merge(binary, root):
    """Two adjacent fixed-origin windows must merge into the whole-window envelope."""
    csv_path = root / "split.csv"
    csv_path.write_text(
        "# clock,id,name,origin_ns,ns_per_tick\n"
        "clock,1,span,0,1\n"
        "# point,clock_id,ordinal,tick,hex_bits\n"
        "point,1,1,0,8000000000000000\n"   # -0
        "point,1,2,1,0000000000000000\n"   # +0
        "point,1,3,2,3ff0000000000000\n"   # 1.0
        "point,1,4,3,bff0000000000000\n"   # -1.0
        "point,1,5,4,7ff0000000000000\n"   # +inf
        "point,1,6,5,fff0000000000000\n"   # -inf in the straddled seam bucket
        "point,1,7,6,7ff8000000000001\n"   # quiet NaN
        "point,1,8,7,4000000000000000\n"   # 2.0
        "point,1,9,8,8000000000000001\n"   # -subnormal
    )
    archive = root / "split.qsp"
    sealed = json.loads(run(binary, "seal", "-segment", 3, "-format", 2, csv_path, archive).stdout)
    assert sealed["samples"] == 9

    def envelope(frm, to, origin=0):
        return json.loads(run(
            binary, "envelope", "-width", 3, "-origin", origin,
            "-from", frm, "-to", to, archive,
        ).stdout)

    gold = envelope(0, 8)
    first = envelope(0, 4)   # covers seam bucket [3,5] times 3,4
    second = envelope(5, 8)  # covers seam bucket time 5
    a_json, b_json = root / "split-a.json", root / "split-b.json"
    a_json.write_text(json.dumps(first))
    b_json.write_text(json.dumps(second))
    merged = json.loads(run(binary, "envelope-merge", a_json, b_json).stdout)
    assert merged["complete"] is True
    assert merged["coverage"]["overlaps"] == [] and merged["coverage"]["gaps"] == []

    def keyed(report_or_merged):
        return {(b["clock"], b["start"]): b for b in report_or_merged["buckets"]}

    gold_buckets, merged_buckets = keyed(gold), keyed(merged)
    assert set(gold_buckets) == set(merged_buckets)
    for key, gb in gold_buckets.items():
        mb = merged_buckets[key]
        for field in ("index", "end", "count", "nans", "positive_zeros", "negative_zeros"):
            assert gb[field] == mb[field], (key, field, gb[field], mb[field])
        for field in ("first", "last", "min", "max"):
            assert gb[field] == mb[field], (key, field)
        assert mb["coverage"]["status"] == "complete"

    seam = merged_buckets[(1, 3)]  # grid bucket [3,5] fused across the split
    assert seam["count"] == 3
    assert seam["min"]["bits"] == "fff0000000000000"
    assert seam["max"]["bits"] == "7ff0000000000000"
    witness = json.loads(run(
        binary, "segment", "-offset", seam["min"]["source"]["offset"],
        "-row", seam["min"]["source"]["row"], archive,
    ).stdout)["point"]
    assert witness["bits"] == "fff0000000000000" and witness["ordinal"] == 6

    # Overlapping windows are reported and fail with status 3.
    overlap_a = root / "split-oa.json"
    overlap_b = root / "split-ob.json"
    overlap_a.write_text(json.dumps(envelope(0, 5)))
    overlap_b.write_text(json.dumps(envelope(4, 8)))
    overlap = json.loads(run(
        binary, "envelope-merge", overlap_a, overlap_b, expected=3,
    ).stdout)
    assert overlap["complete"] is False
    assert any(i["start"] <= 4 and i["end"] >= 5 for i in overlap["coverage"]["overlaps"])
    assert keyed(overlap)[(1, 3)]["coverage"]["status"] == "overlap"

    # A gap between windows is reported and the populated buckets it cuts
    # through are flagged (here the missing instants are 4..6).
    gap_a = root / "split-ga.json"
    gap_b = root / "split-gb.json"
    gap_a.write_text(json.dumps(envelope(0, 3)))
    gap_b.write_text(json.dumps(envelope(7, 8)))
    gap = json.loads(run(
        binary, "envelope-merge", gap_a, gap_b, expected=3,
    ).stdout)
    assert gap["complete"] is False
    assert gap["coverage"]["gaps"] == [{"start": 4, "end": 6}]
    gap_keys = keyed(gap)
    assert gap_keys[(1, 3)]["coverage"]["status"] == "gap"
    assert gap_keys[(1, 6)]["coverage"]["status"] == "gap"
    return {"split_merge": "passed"}


def smoke(binary, root):
    old, new = (root / "old.qsp", root / "new.qsp")
    source = Path(__file__).resolve().parents[1] / "examples" / "clocks.csv"
    for version, file in [(1, old), (2, new)]:
        written = json.loads(run(binary, "seal", "-segment", 2, "-format", version, source, file).stdout)
        assert written["samples"] == 8 and written["segments"] == 4, written
        output = rows(run(binary, "query", "-order", "identity", file).stdout)
        assert [as_key(row) for row in output] == EXPECTED
        indexed = rows(run(binary, "query", "-from", 0, "-to", 4, file).stdout)
        physical = rows(run(binary, "query", "-physical", "-from", 0, "-to", 4, file).stdout)
        assert indexed == physical and len(indexed) == 5
        audit = json.loads(run(binary, "verify", file).stdout)
        assert audit["directory_valid"] and audit["matching_entries"] == 4
        row = output[2]
        origin = row["source"]
        witness = json.loads(run(
            binary, "segment", "-offset", origin["offset"], "-row", origin["row"], file,
        ).stdout)
        assert witness["point"] == row
    exported = root / "export.csv"
    sealed = root / "sealed.qsp"
    run(binary, "export", "-order", "time", new, exported)
    run(binary, "seal", "-format", 1, "-compression", "raw", exported, sealed)
    comparison = json.loads(run(binary, "compare", old, sealed).stdout)
    assert comparison["complete"] and comparison["equal"] == 8
    base = json.loads(run(binary, "fingerprint", new).stdout)
    run(binary, "repack", "-format", 1, new, sealed)
    repacked = json.loads(run(binary, "fingerprint", sealed).stdout)
    assert [row["sha256"] for row in base["clocks"]] == [row["sha256"] for row in repacked["clocks"]]
    near = json.loads(run(binary, "nearest", "-at", 0, old).stdout)
    assert near["before"]["point"]["ordinal"] == 5 and near["after"] == near["before"]
    envelope = json.loads(run(binary, "envelope", "-width", 1, "-from", 0, "-to", 0, new).stdout)
    first = envelope["buckets"][0]
    assert first["negative_zeros"] == 1 and first["min"]["bits"] == "8000000000000000"
    split_check = envelope_split_merge(binary, root)
    cadence = json.loads(run(binary, "cadence", "-top", 2, new).stdout)["tracks"][0]
    assert cadence["minimum_ns"] == 0 and cadence["maximum_ns"] == 4 and cadence["skipped_ordinals"] == 2
    requests = '\n'.join([
        '{"id":"signed-zero","clocks":["bench-a"],"from":0,"to":0}',
        '{"id":"mistake","from":2,"to":1}',
        '{"id":"retry","clocks":["bench-b"],"from":5,"to":5}',
    ]) + '\n'
    session = rows(run(binary, "session", new, input_text=requests).stdout)
    assert [r["id"] for r in session] == ["signed-zero", "mistake", "retry"]
    assert session[0]["rows"][0]["bits"] == "8000000000000000"
    assert "error" in session[1] and session[2]["rows"][0]["ordinal"] == 3
    return {"status": "public smoke passed", "revisions": [1, 2], "rows": 8, "window_rows": 5,
            "split_merge": split_check["split_merge"]}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, required=True)
    args = parser.parse_args()
    with TemporaryDirectory(prefix="quillspan-smoke-") as folder:
        print(json.dumps(smoke(args.binary.resolve(), Path(folder)), sort_keys=True))


if __name__ == "__main__":
    main()
