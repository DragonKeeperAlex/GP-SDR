"""Read one isolated station trial after shutdown. No station API or radio access."""
import argparse
import collections
import csv
import gzip
import json
import time
from pathlib import Path


def summary(events):
    start = next(e for e in events if e["event"] == "running")
    samples = [e for e in events if e["event"] == "sample"]
    stopped = next((e for e in events if e["event"] == "stopped"), {})
    result = dict(start=start["time"], deadline=start["deadline"],
                  last_sample=samples[-1]["time"], samples=len(samples),
                  peak_rss_kib=max(e["rss"] for e in samples),
                  free_change_bytes=samples[-1]["free"] - samples[0]["free"],
                  clean_stop=stopped.get("success", False) and events[-1].get("code") == 0,
                  jobs={})
    for key, name in start["jobs"].items():
        rows = [e["rows"][key] for e in samples if key in e["rows"]]
        result["jobs"][key] = dict(name=name, last_checks=rows[-1]["checks"],
            passes=rows[-1]["passes"], resets=max(r["resets"] for r in rows),
            stalled_samples=sum(bool(r["stalls"]) for r in rows),
            warnings=sum(bool(r["warning"]) for r in rows),
            errors=sum(bool(r["error"]) for r in rows),
            missing_samples=len(samples)-len(rows))
    return result


def coverage(directory, jobs):
    outcomes = collections.Counter()
    counts = collections.defaultdict(lambda: [0, 0])
    seen = set()
    duplicates = 0
    paths = list(directory.glob("coverage-*/capture-intervals.jsonl*"))
    paths.append(directory / "capture-intervals.jsonl")
    for path in paths:
        if path.name not in ("capture-intervals.jsonl", "capture-intervals.jsonl.gz"):
            continue
        with (gzip.open if path.suffix == ".gz" else open)(path, "rb") as stream:
            for line in stream:
                row = json.loads(line)
                key = row["jobID"]
                if key not in jobs:
                    raise ValueError("Unexpected job in isolated run")
                c = row["coverage"]
                identity = key, row["id"], c["outcome"]
                if identity in seen:
                    duplicates += 1
                    continue
                seen.add(identity)
                outcomes[c["outcome"]] += 1
                for channel in c.get("channels") or ():
                    pair = counts[key, channel["frequencyHz"]]
                    pair[0] += 1
                    pair[1] += int(channel["active"])
    return counts, outcomes, duplicates


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("trial", type=Path)
    parser.add_argument("--wait", type=int, default=0, help="maximum seconds to wait for exit")
    args = parser.parse_args()
    root = args.trial
    deadline = time.monotonic() + args.wait
    while True:
        lines = (root / "status.jsonl").read_bytes().splitlines(keepends=True)
        events = [json.loads(line) for line in lines if line.endswith(b"\n")]
        if events and events[-1]["event"] == "exit":
            break
        if time.monotonic() >= deadline:
            raise SystemExit("Trial still open. No archive scan performed.")
        time.sleep(20)
    report = summary(events)
    counts, outcomes, duplicates = coverage(root / "data/Data", report["jobs"])
    report.update(outcomes=outcomes, duplicate_intervals=duplicates)
    for key, job in report["jobs"].items():
        values = [v for (k, _), v in counts.items() if key == k]
        job.update(checks=sum(v[0] for v in values), active_checks=sum(v[1] for v in values),
                   frequencies=len(values), active_frequencies=sum(v[1] > 0 for v in values))
    with (root / "frequencies.csv").open("x", newline="") as out:
        writer = csv.writer(out)
        writer.writerow(["job", "frequency_Hz", "checks", "active_checks", "active_percent"])
        for (key, freq), (n, hits) in sorted(counts.items()):
            writer.writerow([report["jobs"][key]["name"], freq, n, hits, round(100*hits/n, 5)])
    with (root / "summary.json").open("x") as out:
        json.dump(report, out, indent=2)


if __name__ == "__main__":
    main()
