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


def smoke_overflow(binary, root):
    """Points whose local tick/ordinal are valid but whose common ns overflow
    int64 must still seal, recover by clock+ordinal, and stay out of time
    windows while their projectable siblings remain visible."""
    csv_path = root / "overflow.csv"
    csv_path.write_text(
        "# last wide-a points project past the signed int64 nanosecond range\n"
        "clock,1,wide-a,9223372036854775000,1000\n"
        "clock,2,steady-b,0,1\n"
        "point,1,10,0,3ff0000000000000\n"
        "point,1,11,1,4000000000000000\n"
        "point,1,12,2,4008000000000000\n"
        "point,2,0,0,3ff0000000000000\n"
        "point,2,1,1,4000000000000000\n"
        "point,2,2,2,4008000000000000\n"
        "point,1,13,3,4010000000000000\n",
        encoding="utf-8",
    )
    t0 = 9223372036854775000
    untimed = {11: (1, "4000000000000000"), 12: (2, "4008000000000000"),
               13: (3, "4010000000000000")}
    for version in (1, 2):
        archive = root / f"overflow-v{version}.qsp"
        receipt = json.loads(run(
            binary, "seal", "-segment", 3, "-format", version, csv_path, archive,
        ).stdout)
        assert receipt["samples"] == 7 and receipt["untimed_samples"] == 3, receipt
        assert receipt["segments"] == 3, receipt

        identity = rows(run(binary, "query", "-order", "identity", archive).stdout)
        assert [(r["clock"], r["ordinal"], r["tick"], r["bits"]) for r in identity] == [
            (1, 10, 0, "3ff0000000000000"),
            (1, 11, 1, "4000000000000000"),
            (1, 12, 2, "4008000000000000"),
            (1, 13, 3, "4010000000000000"),
            (2, 0, 0, "3ff0000000000000"),
            (2, 1, 1, "4000000000000000"),
            (2, 2, 2, "4008000000000000"),
        ], identity
        by_ordinal = {(r["clock"], r["ordinal"]): r for r in identity}
        good = by_ordinal[(1, 10)]
        assert good["time"] == t0 and good["time_valid"] is True, good
        for ordinal, (tick, bits) in untimed.items():
            row = by_ordinal[(1, ordinal)]
            assert row["time"] is None and row["time_valid"] is False, row
            assert row["tick"] == tick and row["bits"] == bits, row

        window_args = ["query", "-from", str(t0 - 1807), "-to", "9223372036854775807", archive]
        indexed = rows(run(binary, *window_args).stdout)
        physical = rows(run(binary, "query", "-physical",
                            "-from", str(t0 - 1807), "-to", "9223372036854775807", archive).stdout)
        assert [(r["clock"], r["ordinal"]) for r in indexed] == [(1, 10)], indexed
        assert indexed == physical

        other = rows(run(binary, "query", "-clock", "steady-b", "-from", 0, "-to", 2, archive).stdout)
        assert [(r["clock"], r["ordinal"], r["time"]) for r in other] == [
            (2, 0, 0), (2, 1, 1), (2, 2, 2),
        ], other

        recovered = rows(run(binary, "query", "-clock", "wide-a", "-ordinals", "11:13", archive).stdout)
        assert [(r["ordinal"], r["tick"], r["bits"], r["time"], r["time_valid"]) for r in recovered] == [
            (11, 1, "4000000000000000", None, False),
            (12, 2, "4008000000000000", None, False),
            (13, 3, "4010000000000000", None, False),
        ], recovered

        audit = json.loads(run(binary, "verify", archive).stdout)
        assert audit["directory_valid"] and audit["matching_entries"] == 3, audit
        assert audit["untimed_samples"] == 3 and audit["untimed_segments"] == 2, audit

    session = rows(run(binary, "session", root / "overflow-v2.qsp",
                       input_text='{"id":"recover","clocks":["wide-a"],"ordinals":"11:13"}\n'
                                  '{"id":"window","from":0,"to":2}\n').stdout)
    assert [r["id"] for r in session] == ["recover", "window"]
    assert [(r["ordinal"], r["time"]) for r in session[0]["rows"]] == [(11, None), (12, None), (13, None)]
    assert [r["ordinal"] for r in session[1]["rows"]] == [0, 1, 2]
    return {"overflow_versions": [1, 2], "overflow_rows": 7, "overflow_untimed": 3}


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
    overflow = smoke_overflow(binary, root)
    return {"status": "public smoke passed", "revisions": [1, 2], "rows": 8, "window_rows": 5,
            **overflow}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, required=True)
    args = parser.parse_args()
    with TemporaryDirectory(prefix="quillspan-smoke-") as folder:
        print(json.dumps(smoke(args.binary.resolve(), Path(folder)), sort_keys=True))


if __name__ == "__main__":
    main()
