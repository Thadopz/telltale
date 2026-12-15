import asyncio
import json
import os
import random
import secrets
import socket
import subprocess
import sys
import time
from collections import defaultdict
from pathlib import Path


CALIBRATION = "--calibration" in sys.argv
OUTPUT = Path(__file__).resolve().parents[2] / "temp" / (
    "p15-data" if CALIBRATION else "p14-data"
)
HOST = "127.0.0.1"
MODES = {"normal": [], "delay": ["delay", "15ms"], "loss": ["loss", "4%"]}


def kernel():
    rows = [
        line.split() for line in Path("/proc/net/snmp").read_text().splitlines()
        if line.startswith("Tcp:")
    ]
    values = dict(zip(*rows))
    return {
        "lab_tcp_retrans_segs_total": int(values["RetransSegs"]),
        "lab_tcp_out_segs_total": int(values["OutSegs"]),
    }


async def echo(reader, writer):
    try:
        while data := await reader.read(256):
            writer.write(data)
            await writer.drain()
    finally:
        writer.close()


class DatagramEcho(asyncio.DatagramProtocol):
    def connection_made(self, transport):
        self.transport = transport

    def datagram_received(self, data, address):
        self.transport.sendto(data, address)


class Probe(asyncio.DatagramProtocol):
    def __init__(self):
        self.pending = {}
        self.sent = self.expired = 0
        self.times = []

    def datagram_received(self, data, address):
        started = self.pending.pop(data, None)
        if started is not None:
            self.times.append(time.monotonic() - started)

    def expire(self, data):
        if self.pending.pop(data, None) is not None:
            self.expired += 1

    async def run(self, transport):
        loop = asyncio.get_running_loop()
        while True:
            self.sent += 1
            data = self.sent.to_bytes(8, "big")
            self.pending[data] = time.monotonic()
            transport.sendto(data)
            loop.call_later(0.4, self.expire, data)
            await asyncio.sleep(0.01)


async def client(port, times):
    reader, writer = await asyncio.open_connection(HOST, port)
    try:
        while True:
            started = time.monotonic()
            writer.write(b"x" * 128)
            await reader.readexactly(128)
            times.append(time.monotonic() - started)
            await asyncio.sleep(max(0, 0.05 - times[-1]))
    finally:
        writer.close()


async def collect(mode):
    loop = asyncio.get_running_loop()
    server = await asyncio.start_server(echo, HOST, 0)
    port = server.sockets[0].getsockname()[1]
    udp, _ = await loop.create_datagram_endpoint(DatagramEcho, local_addr=(HOST, 0))
    sender, probe = await loop.create_datagram_endpoint(
        Probe, remote_addr=udp.get_extra_info("sockname")
    )
    tcp = []
    tasks = [asyncio.create_task(client(port, tcp)) for _ in range(12)]
    tasks.append(asyncio.create_task(probe.run(sender)))
    windows, samples, records = {}, [], {}
    count = 0
    for phase in ("baseline", "incident"):
        if phase == "incident" and MODES[mode]:
            subprocess.run(
                ["tc", "qdisc", "add", "dev", "lo", "root", "netem", *MODES[mode]],
                check=True,
            )
        await asyncio.sleep(2)
        deadline = loop.time()
        for index in range(36):
            count += len(tcp)
            tcp.clear()
            probe.times.clear()
            previous = probe.expired
            deadline += 1
            await asyncio.sleep(deadline - loop.time())
            for task in tasks:
                if task.done():
                    task.result()
                    raise RuntimeError("流量任务意外结束")
            timestamp = int(time.time())
            expired = probe.expired - previous
            values = {
                **kernel(),
                "lab_tcp_echo_rtt_seconds": sum(tcp) / len(tcp),
                "lab_tcp_echo_requests_total": count + len(tcp),
                "lab_udp_echo_rtt_seconds": sum(probe.times) / len(probe.times),
                "lab_udp_probe_sent_total": probe.sent,
                "lab_udp_probe_timeouts_total": probe.expired,
                "lab_udp_probe_timeout_ratio": expired / (expired + len(probe.times)),
            }
            samples.append((timestamp, values))
            if index == 0:
                windows[phase] = {"start": timestamp}
            if timestamp != windows[phase]["start"] + index:
                raise RuntimeError("采样时间不连续")
        windows[phase]["end"] = timestamp
        records[phase] = subprocess.check_output(
            ["tc", "-s", "qdisc", "show", "dev", "lo"], text=True
        )
    return windows, samples, records


def save(name, data):
    (OUTPUT / name).write_text(json.dumps(data, indent=2) + "\n")


def main():
    OUTPUT.mkdir(parents=True, exist_ok=True)
    if any(OUTPUT.iterdir()):
        raise RuntimeError(f"请先归档已有采集目录 {OUTPUT}")
    modes = ["delay", "loss"] * 2 + ["normal"] * (3 if CALIBRATION else 1)
    random.SystemRandom().shuffle(modes)
    jobs = {}
    for mode in modes:
        service = "svc-" + secrets.token_hex(3)
        while service in jobs:
            service = "svc-" + secrets.token_hex(3)
        process = subprocess.Popen(
            ["unshare", "-n", sys.executable, __file__, mode],
            stdout=subprocess.PIPE,
            text=True,
        )
        jobs[service] = (mode, process)
    windows, truth, records = [], {}, {}
    series = defaultdict(list)
    for service, (mode, process) in jobs.items():
        output, _ = process.communicate()
        if process.returncode:
            raise RuntimeError(service)
        bounds, samples, records[service] = json.loads(output)
        windows.append(dict(service=service, environment="lab", **bounds))
        truth[service] = dict(mode=mode, netem=MODES[mode])
        for timestamp, values in samples:
            for metric, value in values.items():
                key = metric + '{environment="lab",service="' + service + '"}'
                series[key].append(f"{key} {value} {timestamp}\n")
    save("truth.json", truth)
    save("tc.json", records)
    save("windows.json", windows)
    with (OUTPUT / "samples.om").open("w") as stream:
        for key in sorted(series):
            stream.writelines(series[key])
        stream.write("# EOF\n")


if __name__ == "__main__":
    if sys.argv[1:] in ([], ["--calibration"]):
        main()
    else:
        if os.path.samefile("/proc/self/ns/net", f"/proc/{os.getppid()}/ns/net"):
            raise RuntimeError("拒绝操作父进程网络")
        if socket.if_nameindex() != [(1, "lo")]:
            raise RuntimeError("网络命名空间未隔离")
        subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
        print(json.dumps(asyncio.run(collect(sys.argv[1]))))
