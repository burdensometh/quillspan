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
    for archive in (old, new):
        index_info = json.loads(run(binary, "bitindex", "-build", archive).stdout)
        assert index_info["index"]["segments"] == 4, index_info
        # Exact negative zero: distinct from positive zero and from the NaNs.
        found = run(binary, "locate", "-bits", "8000000000000000", archive)
        located = rows(found.stdout)
        assert len(located) == 1 and located[0]["ordinal"] == 5 and located[0]["class"] == "negative-zero"
        report = json.loads(found.stderr)
        assert report["strategy"] == "bitindex" and report["total_segments"] == 4
        assert report["candidate_segments"] == 1 and report["io"]["data_bodies"] == 1, report
        # Positive zero and each NaN payload are independent lookups.
        plus_zero = rows(run(binary, "locate", "-bits", "0000000000000000", archive).stdout)
        assert [r["ordinal"] for r in plus_zero] == [4]
        nan_a = rows(run(binary, "locate", "-bits", "7ff8000000000111", archive).stdout)
        nan_b = rows(run(binary, "locate", "-bits", "7ff0000000000029", archive).stdout)
        assert [r["ordinal"] for r in nan_a] == [0] and [r["ordinal"] for r in nan_b] == [2]
        # Multiple patterns in one request.
        multi = rows(run(binary, "locate", "-bits", "8000000000000000,7ff0000000000000", archive).stdout)
        assert sorted(r["bits"] for r in multi) == ["7ff0000000000000", "8000000000000000"]
        # Every emitted row carries clock, ordinal and in-segment position.
        row = located[0]
        assert row["clock"] == 1 and row["ordinal"] == 5
        assert {"offset", "segment", "row"} <= set(row["source"])
        # Physical fallback reads every segment and returns the same rows.
        fallback = run(binary, "locate", "-build-index=false", "-bits", "8000000000000000", archive)
        physical_report = json.loads(fallback.stderr)
        assert physical_report["strategy"] == "physical"
        assert physical_report["visited_segments"] == 4 and physical_report["io"]["data_bodies"] == 4
        assert rows(fallback.stdout) == located
    return {"status": "public smoke passed", "revisions": [1, 2], "rows": 8, "window_rows": 5}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, required=True)
    args = parser.parse_args()
    with TemporaryDirectory(prefix="quillspan-smoke-") as folder:
        print(json.dumps(smoke(args.binary.resolve(), Path(folder)), sort_keys=True))


if __name__ == "__main__":
    main()
