import argparse
import hashlib
import json
import subprocess
from pathlib import Path

import pandas as pd


def convert(index, folders, dest, binary):
    dest.mkdir(exist_ok=True, parents=True)
    manifest = dest / "manifest.json"
    cases = {}
    datasets = []
    for item in pd.read_csv(index).itertuples():
        name = item.case
        if not name.isidentifier():
            raise ValueError("invalid case name")
        paths = [folder / (name + ".parquet") for folder in folders]
        source = next(path for path in paths if path.is_file())
        if hashlib.sha256(source.read_bytes()).hexdigest() != item.sha256:
            raise ValueError("input digest mismatch")
        frame = pd.read_parquet(source)
        if not frame.time.diff().dropna().eq(1).all():
            raise ValueError("expected a one-second RCAEval grid")
        code = "sample_" + item.sha256[:16]
        if code in cases:
            raise ValueError("duplicate dataset")
        columns = frame.drop(columns="time").columns
        if any(column.count("_") != 1 for column in columns):
            raise ValueError("expected RE2-OB service_metric columns")
        cases[code] = {
            "metrics_file": code + ".csv",
            "services": sorted({column.split("_")[0] for column in columns}),
        }
        frame.to_csv(dest / cases[code]["metrics_file"], index=False)
        datasets.append((code, source))
    manifest.write_text(json.dumps({"cases": cases}, indent=2), encoding="utf-8")
    samples = missing = 0
    for code, source in datasets:
        frame = pd.read_parquet(source)
        output = dest / (code + ".replayed.csv")
        with output.open("wb") as stream:
            subprocess.run([
                str(binary.resolve()), "-manifest", str(manifest.resolve()), "-case", code,
                "-start", str(int(frame.time.iloc[0])), "-end", str(int(frame.time.iloc[-1])),
            ], stdout=stream, check=True)
        replayed = pd.read_csv(output, engine="pyarrow")
        pd.testing.assert_frame_equal(
            frame, replayed, check_like=True, check_dtype=False, check_exact=True,
        )
        # 恢复相同列顺序和数值类型，避免改变下游浮点聚合顺序。
        replayed = replayed[frame.columns].astype(frame.dtypes)
        pd.testing.assert_frame_equal(frame, replayed, check_exact=True)
        replayed.to_parquet(dest / (code + ".replayed.parquet"), index=False)
        samples += len(frame) * (len(frame.columns) - 1)
        missing += int(frame.isna().sum().sum())
    print(f"verified {len(cases)} cases, {samples} metric cells, {missing} missing")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--index", type=Path, required=True)
    parser.add_argument("--data", type=Path, nargs="+", required=True)
    parser.add_argument("--dest", type=Path, required=True)
    parser.add_argument("--binary", type=Path, required=True)
    args = parser.parse_args()
    convert(args.index, args.data, args.dest, args.binary)
