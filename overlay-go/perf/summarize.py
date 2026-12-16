#!/usr/bin/env python3
"""Summarize a perf/run.sh results directory as Markdown: one row per scenario's transfer phase."""
import glob
import json
import os
import sys


def row(name, r):
    t = r["phases"].get("transfer", {})
    lat = t.get("latencyMs", {})
    m = r.get("mongo") or {}
    cb = r["phases"].get("arc-ingest")
    pi = r["phases"].get("post-issue")
    res = r.get("resources") or {}
    return "| {} | {} | {} | {} | {:.0f} | {:.1f} | {:.1f} | {:.1f} | {:.0f} | {:.0f} | {} | {} | {} |".format(
        name,
        r["config"]["workers"],
        t.get("ok", 0),
        t.get("failed", 0),
        t.get("tps", 0),
        lat.get("p50", 0),
        lat.get("p99", 0),
        lat.get("max", 0),
        t.get("beefBytesAvg", 0),
        m.get("bytesPerTx", 0),
        "{} ok / {} fail, p50 {:.1f} ms".format(cb["ok"], cb["failed"], cb["latencyMs"]["p50"]) if cb and cb["ok"] + cb["failed"] else "",
        "p50 {:.1f} ms".format(pi["latencyMs"]["p50"]) if pi and pi["ok"] else "",
        "{:.2f} / {:.2f} / {:.0f}".format(res["overlayCpuMsPerTx"], res["mongoCpuMsPerTx"], res["mongoWriteKiBPerTx"]) if res else "",
    )


def main(out):
    files = sorted(glob.glob(os.path.join(out, "*.json")), key=os.path.getmtime)
    print("# Overlay performance run\n")
    env = os.path.join(out, "environment.txt")
    if os.path.exists(env):
        print("```\n" + open(env).read().strip() + "\n```\n")
    print("| scenario | workers | ok | failed | tps | p50 ms | p99 ms | max ms | BEEF B | Mongo B/tx | arc-ingest | mint after | CPU ms overlay / mongo, KiB written per tx |")
    print("|---|---|---|---|---|---|---|---|---|---|---|---|---|")
    for f in files:
        r = json.load(open(f))
        print(row(os.path.basename(f)[:-5], r))
    for f in glob.glob(os.path.join(out, "*restart.txt")):
        print("\n" + open(f).read().strip())


if __name__ == "__main__":
    main(sys.argv[1])
