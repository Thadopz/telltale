import csv
import hashlib
import json
import subprocess
from collections import Counter
from datetime import datetime
from pathlib import Path


root = Path(__file__).resolve().parents[1]
out = root / "reports/p6"
replay = root / "temp/phase1-review/p5"


def windows():
    protocol = (out / "protocol.md").read_text(encoding="utf-8")
    index = root / "reports/p5/manifest.csv"
    manifest = replay / "manifest.json"
    for path in [index, index.parent / "corrected/floors.json", manifest]:
        if hashlib.sha256(path.read_bytes()).hexdigest() not in protocol:
            raise ValueError(f"frozen input changed: {path}")
    with index.open(encoding="utf-8") as stream:
        cases = list(csv.DictReader(stream))
    if Counter(row["repetition"] for row in cases) != {"1": 24, "2": 30, "3": 30}:
        raise ValueError("unexpected cohort sizes")
    entries = json.loads(manifest.read_bytes())["cases"]
    if len(entries) != 84 or len({row["case"] for row in cases}) != 84:
        raise ValueError("unexpected case count")
    for row in cases:
        case = row["case"]
        rep = int(row["repetition"])
        code = "sample_" + row["sha256"][:16]
        folder = "p5" if rep == 1 else "p4"
        source = root / "reports" / folder / "data" / (case + ".parquet")
        if hashlib.sha256(source.read_bytes()).hexdigest() != row["sha256"]:
            raise ValueError(f"unexpected source: {case}")
        if entries[code]["metrics_file"] != code + ".csv":
            raise ValueError(f"unexpected replay: {code}")
        digest = hashlib.sha256((replay / (code + ".csv")).read_bytes()).hexdigest()
        if rep == 2:
            continue
        start = int(row["time_start"])
        offset = 210 + int(hashlib.sha256(case.encode()).hexdigest(), 16) % 76
        fault_start = int(row["inject_time"]) - offset
        if fault_start < start + 420 or fault_start + 419 > int(row["time_end"]):
            raise ValueError(f"invalid window: {case}")
        for injected, second in [(False, start), (True, fault_start)]:
            yield {"ID": code, "Start": second}, row, injected, digest


def grade(result, row, injected, digest):
    candidates = result["candidates"] or []
    top = [item["service"] for item in candidates]
    trigger = datetime.fromisoformat(result["first_trigger"].replace("Z", "+00:00"))
    if bool(top) != (trigger.year > 1) or len(set(top)) != len(top) or len(top) > 3:
        raise ValueError("invalid candidate or trigger")
    error = result["Error"]
    if not error and result["Metrics"] != int(row["n_metrics"]):
        error = "metric count mismatch"
    early = injected and bool(top) and trigger.timestamp() <= int(row["inject_time"])
    detected = injected and bool(top) and not early and not error
    truth = row["root_cause_service"]
    return dict(
        case=row["case"], rep=int(row["repetition"]), fault=row["fault"], truth=truth,
        injected=injected, start=result["Start"], inject_time=row["inject_time"] if injected else "",
        persistence=result["Persistence"], first_trigger=result["first_trigger"] if top else "",
        candidates="|".join(top), detected=detected, top1=detected and truth in top[:1],
        top3=detected and truth in top, fp=not injected and bool(top), early=early,
        gap=result["incomplete"] or bool(error), skipped=result["skipped"],
        fallback=result["floor_fallback"], error=error, csv_sha256=digest,
    )


def summarize(rows, rep, count):
    batch = [r for r in rows if r["rep"] == rep and r["persistence"] == count]
    n = len(batch) // 2
    stats = {
        key: sum(r[key] for r in batch)
        for key in ("detected", "top1", "top3", "fp", "early", "gap", "skipped", "fallback")
    }
    errors = sum(bool(r["error"]) for r in batch)
    passed = (
        not errors and 100 * stats["detected"] >= 90 * n
        and 100 * stats["top3"] >= 85 * n and 100 * stats["fp"] <= 5 * n
        and stats["early"] <= 1
    )
    return dict(rep=rep, persistence=count, pairs=n, **stats, errors=errors, passed=passed)


def save(name, rows):
    with (out / name).open("w", encoding="utf-8", newline="") as stream:
        writer = csv.DictWriter(stream, fieldnames=list(rows[0]), lineterminator="\n")
        writer.writeheader()
        writer.writerows(rows)


def main():
    samples = list(windows())
    requests = "".join(json.dumps(sample[0]) + "\n" for sample in samples)
    raw = subprocess.run(
        ["go", "run", "./cmd/telltale-detection-eval"], cwd=root,
        input=requests, text=True, stdout=subprocess.PIPE, check=True,
    ).stdout
    expected = [
        (query, row, injected, digest, count)
        for query, row, injected, digest in samples for count in (3, 4, 5)
    ]
    rows = []
    for line, sample in zip(raw.splitlines(), expected, strict=True):
        query, row, injected, digest, count = sample
        result = json.loads(line)
        if result["Persistence"] != count or any(result[k] != v for k, v in query.items()):
            raise ValueError("replay response mismatch")
        rows.append(grade(result, row, injected, digest))
    summary = [summarize(rows, rep, count) for rep in (1, 3) for count in (3, 4, 5)]
    save("scores.csv", rows)
    save("summary.csv", summary)
    print((out / "summary.csv").read_text())
    if any(r["error"] for r in rows):
        raise RuntimeError(Counter(r["error"] for r in rows if r["error"]))


if __name__ == "__main__":
    main()
