import argparse
import json
import math
import re
from collections import Counter
from datetime import datetime
from pathlib import Path


LAYERS = {
    "application": {"lab_tcp_echo_rtt_seconds"},
    "tcp": {"lab_tcp_retrans_segs_total"},
    "udp": {"lab_udp_probe_timeouts_total", "lab_udp_probe_timeout_ratio"},
}
METRICS = set.union(
    *LAYERS.values(),
    {"lab_udp_probe_sent_total", "lab_udp_echo_rtt_seconds"},
)


def load(path):
    return json.loads(path.read_text(encoding="utf-8-sig"))


def matches(request, window):
    if request.get("source") != "network":
        return False
    if any(request.get(key) != window[key] for key in ("service", "environment")):
        return False
    for phase, prefix in (("baseline", "baseline_"), ("incident", "")):
        for bound in ("start", "end"):
            try:
                value = request[prefix + bound]
                stamp = datetime.fromisoformat(value.replace("Z", "+00:00"))
            except (KeyError, AttributeError, ValueError):
                return False
            if stamp.tzinfo is None or stamp.timestamp() != window[phase][bound]:
                return False
    return True


def number(value):
    return type(value) in (int, float) and math.isfinite(value)


def evidence(audit, window):
    measured = {}
    verified = 0
    for call in audit.get("calls") or []:
        if call.get("name") != "compare_windows" or call.get("valid") is not True:
            continue
        result = call.get("result") or {}
        if call.get("failed") or result.get("status") != "success":
            continue
        data = result.get("data") or {}
        if not matches(call.get("args") or {}, window):
            continue
        if not matches(data.get("request") or {}, window):
            continue
        verified += 1
        for signal in data.get("signals") or []:
            name = signal.get("name")
            if name not in METRICS:
                continue
            key = "observed_rate_per_second" if name.endswith("_total") else "mean"
            pair = {
                phase: (signal.get(phase) or {}).get(key)
                for phase in ("baseline", "current")
            }
            complete = all(
                signal[phase].get("status") == "ok" and not signal[phase].get("truncated")
                for phase in pair if signal.get(phase)
            )
            if complete and all(number(value) for value in pair.values()):
                measured[name] = {"stat": key, **pair}
                if signal.get("calibration") and data.get("step_seconds") == 1 and all(
                    signal[phase].get("samples") == 36 for phase in pair
                ):
                    measured[name]["calibration"] = signal["calibration"]
    return verified, measured


def read_response(path):
    usage = Counter()
    last = ""
    with path.open(encoding="utf-8-sig") as events:
        for line in events:
            if not line.strip():
                continue
            event = json.loads(line)
            item = event.get("item") or {}
            if event["type"] == "item.completed" and item.get("type") == "agent_message":
                last = item.get("text")
            if event["type"] == "turn.completed":
                usage.update(event.get("usage") or {})
    try:
        response = json.loads(last)
    except (TypeError, json.JSONDecodeError):
        response = {}
    return response if isinstance(response, dict) else {}, usage


def score(directory, window, expected, calibrated=False):
    service = window["service"]
    folder = directory / service
    errors = []
    try:
        audit = load(folder / "audit.json")
    except (OSError, ValueError) as exc:
        errors.append(f"audit.json: {exc}")
        audit = {}
    try:
        response, usage = read_response(folder / "events.jsonl")
    except (OSError, ValueError, KeyError) as exc:
        errors.append(f"events.jsonl: {exc}")
        response, usage = {}, {}
    verified, measured = evidence(audit, window)
    reads = audit.get("reads")
    seconds = audit.get("seconds")
    verdict = response.get("verdict")
    checks = {
        "exit": audit.get("exit") == "<nil>",
        "verdict": verdict == expected,
        "reads": type(reads) is int and 0 <= reads <= 6,
        "seconds": number(seconds) and 0 <= seconds <= 180,
        "compare_windows": verified > 0,
    }
    for field in ("reason", "limitation"):
        value = response.get(field)
        checks[field] = isinstance(value, str) and value.strip() != ""
    for layer, metrics in LAYERS.items():
        checks[layer] = bool(metrics.intersection(measured))
    if calibrated:
        for protocol in ("tcp", "udp"):
            metric = measured.get(f"lab_{protocol}_echo_rtt_seconds", {})
            band = metric.get("calibration", {})
            checks[f"{protocol}_calibration"] = (
                band.get("state") in {
                    "within_noise_band", "sustained_increase", "sustained_decrease", "mixed"
                }
                and number(band.get("absolute_threshold"))
                and band["absolute_threshold"] >= 0.001
            )
    errors.extend(key for key, ok in checks.items() if not ok)
    return {
        "service": service,
        "expected": expected,
        "verdict": verdict,
        "passed": not errors,
        "errors": errors,
        "reads": reads,
        "seconds": seconds,
        "usage": usage,
        "verified_comparisons": verified,
        "metrics": measured,
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("collection", type=Path)
    parser.add_argument("results", type=Path)
    parser.add_argument("--calibration", action="store_true")
    parser.add_argument("--controls", type=Path, help="同题关闭校准的正常对照结果目录")
    parser.add_argument("--historical", action="store_true", help="只评原五题数据中的正常对照复测")
    args = parser.parse_args()
    if args.historical and args.calibration:
        parser.error("历史回归和新一轮实验需分开评分")
    windows = load(args.collection / "windows.json")
    truth = load(args.collection / "truth.json")
    queues = load(args.collection / "tc.json")
    controls = 3 if args.calibration else 1
    if Counter(item["mode"] for item in truth.values()) != Counter(delay=2, loss=2, normal=controls):
        parser.error(f"必须包含两组延迟、两组丢包和{controls}组正常对照")
    if not truth or Counter(w["service"] for w in windows) != Counter(truth.keys()):
        parser.error("采集窗口和真值中的服务必须非空且一一对应")
    cases = []
    usage = Counter()
    for window in windows:
        service = window["service"]
        if not re.fullmatch(r"svc-[0-9a-f]{6}", service):
            parser.error("服务编号格式错误")
        expected = truth[service]["mode"]
        if args.historical and expected != "normal":
            continue
        queue = queues[service]
        observed = queue["incident"]
        dropped = re.search(r"dropped (\d+)", observed)
        signature = {"normal": "qdisc noqueue", "delay": "delay 15ms", "loss": "loss 4%"}
        if ("qdisc noqueue" not in queue["baseline"] or signature[expected] not in observed
                or not dropped or (int(dropped[1]) > 0) != (expected == "loss")):
            parser.error(f"{service} 内核队列记录与实验条件不符")
        case = score(args.results, window, expected, args.calibration or args.historical)
        if args.controls and expected == "normal":
            if load(args.controls / service / "prompt.json") != load(args.results / service / "prompt.json"):
                parser.error(f"{service} 对照题目不一致")
            control = score(args.controls, window, expected)
            if set(control["errors"]) - {"verdict"} or any(
                "calibration" in metric for metric in control["metrics"].values()
            ):
                parser.error(f"{service} 缺少有效的未校准对照")
            case["control"] = control
        cases.append(case)
        usage.update(case["usage"])
    passed = sum(case["passed"] for case in cases)
    summary = {
        "total": len(cases),
        "correct": sum(case["verdict"] == case["expected"] for case in cases),
        "passed": passed,
        "normal_verdicts": Counter(c["verdict"] for c in cases if c["expected"] == "normal"),
        "control_verdicts": Counter(c["control"]["verdict"] for c in cases if "control" in c),
        "usage": usage,
        "cases": cases,
    }
    print(json.dumps(summary, indent=2, ensure_ascii=False, allow_nan=False))
    return int(passed != len(cases))


if __name__ == "__main__":
    raise SystemExit(main())
