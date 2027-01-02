#!/usr/bin/env python3
"""Measure CI wall time at p50/p95 from GitHub Actions run history.

Passing and failing runs are reported separately so fast failures do not
fake a lower median. Cancelled, unfinished and rerun attempts are dropped
and counted. Budgets only warn: queue and runner variance would make a
hard timing gate flaky, and a flaky gate trains reruns.
"""

from __future__ import annotations

import argparse
from datetime import datetime, timezone
import json
import math
import os
import re
import time
from pathlib import Path
import http.client
import urllib.error
import urllib.request

SCHEMA_VERSION = 1
BUCKETS = ("checkout", "setup", "cache", "build", "test", "other")
STEP_KEYWORDS = (
    ("checkout", ("check out", "checkout")),
    ("cache", ("cache", "restore tools", "save tools")),
    ("setup", ("setup", "set up", "install", "pull container",
               "validate inputs")),
    ("build", ("build",)),
    ("test", ("test", "lint", "check", "validate", "run")),
)


def parse_time(value: str | None) -> datetime | None:
    if not value:
        return None
    try:
        parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=timezone.utc)


def duration(start: str | None, end: str | None) -> float | None:
    begin, finish = parse_time(start), parse_time(end)
    if begin is None or finish is None:
        return None
    return max(0.0, (finish - begin).total_seconds())


def percentile(values: list[float], percent: int) -> float | None:
    if not values:
        return None
    ordered = sorted(values)
    rank = math.ceil(percent / 100 * len(ordered))
    return ordered[max(0, rank - 1)]


def stats(values: list[float]) -> dict:
    return {"n": len(values), "p50": percentile(values, 50),
            "p95": percentile(values, 95)}


def classify_step(name: str) -> str:
    lowered = name.lower()
    for bucket, keywords in STEP_KEYWORDS:
        for keyword in keywords:
            if " " in keyword:
                if keyword in lowered:
                    return bucket
            elif re.search(rf"\b{keyword}\b", lowered):
                return bucket
    return "other"


def _run_group(run: dict, dropped: dict) -> str | None:
    if run.get("run_attempt", 1) > 1:
        dropped["rerun"] += 1
        return None
    if run.get("status") != "completed":
        dropped["unfinished"] += 1
        return None
    conclusion = run.get("conclusion")
    if conclusion == "success":
        return "passing"
    if conclusion in ("failure", "timed_out"):
        return "failing"
    dropped["cancelled" if conclusion == "cancelled" else "other"] += 1
    return None


def _collect(group: dict, run: dict) -> None:
    group["runs"] += 1
    wall = duration(run.get("run_started_at"), run.get("updated_at"))
    if wall is not None:
        group["wall"].append(wall)
    queue = duration(run.get("created_at"), run.get("run_started_at"))
    if queue is not None:
        group["queue"].append(queue)
    buckets = {bucket: 0.0 for bucket in BUCKETS}
    measured_steps = False
    for job in run.get("jobs", []):
        if job.get("conclusion") in ("skipped", "cancelled"):
            continue
        name = job.get("name") or "unknown"
        execution = duration(job.get("started_at"), job.get("completed_at"))
        if execution is not None:
            group["jobs"].setdefault(name, []).append(execution)
        waiting = duration(job.get("created_at"), job.get("started_at"))
        if waiting is not None:
            group["job_queue"].setdefault(name, []).append(waiting)
        for step in job.get("steps") or []:
            seconds = duration(step.get("started_at"), step.get("completed_at"))
            if seconds is not None:
                measured_steps = True
                buckets[classify_step(step.get("name", ""))] += seconds
    if measured_steps:
        for bucket, seconds in buckets.items():
            group["steps"][bucket].append(seconds)


def summarize(runs: list[dict]) -> dict:
    dropped = {"rerun": 0, "unfinished": 0, "cancelled": 0, "other": 0}
    groups = {}
    for name in ("passing", "failing"):
        groups[name] = {"runs": 0, "wall": [], "queue": [], "jobs": {},
                        "job_queue": {},
                        "steps": {bucket: [] for bucket in BUCKETS}}
    for run in runs:
        group = _run_group(run, dropped)
        if group:
            _collect(groups[group], run)
    created = [run["created_at"] for run in runs
               if parse_time(run.get("created_at")) is not None]
    report = {"schema_version": SCHEMA_VERSION, "runs_considered": len(runs),
              "dropped": dropped, "groups": {},
              "sample_created_at": {
                  "earliest": min(created) if created else None,
                  "latest": max(created) if created else None}}
    for name, group in groups.items():
        report["groups"][name] = {
            "runs": group["runs"],
            "wall_seconds": stats(group["wall"]),
            "queue_seconds": stats(group["queue"]),
            "jobs": {job: {"execution_seconds": stats(group["jobs"].get(job, [])),
                           "wait_seconds": stats(group["job_queue"].get(job, []))}
                     for job in sorted(set(group["jobs"]) | set(group["job_queue"]))},
            "step_runner_seconds": {bucket: stats(values) for bucket, values
                                    in group["steps"].items()},
        }
    return report


def _seconds(value: float | None) -> str:
    return "n/a" if value is None else f"{value:.0f}s"


def budget_warnings(report: dict, budget_p50: float,
                    budget_p95: float) -> list[str]:
    wall = report["groups"]["passing"]["wall_seconds"]
    warnings = []
    if wall["n"] < 10:
        return warnings
    if wall["p50"] is not None and wall["p50"] > budget_p50:
        warnings.append(f"passing wall p50 {_seconds(wall['p50'])} exceeds "
                        f"the warning budget {_seconds(budget_p50)}")
    if wall["p95"] is not None and wall["p95"] > budget_p95:
        warnings.append(f"passing wall p95 {_seconds(wall['p95'])} exceeds "
                        f"the warning budget {_seconds(budget_p95)}")
    return warnings


def markdown(report: dict, warnings: list[str]) -> str:
    dropped = report["dropped"]
    lines = [
        "### CI timings (p50/p95, nearest-rank)",
        "",
        f"Runs considered: {report['runs_considered']}. Dropped: "
        f"{dropped['rerun']} reruns, {dropped['unfinished']} unfinished, "
        f"{dropped['cancelled']} cancelled, {dropped['other']} other. "
        "Passing and failing runs are separate so fast failures do not "
        "fake a lower median.",
        "",
    ]
    for warning in warnings:
        lines.append(f"> Warning: {warning}. Budgets warn only; they do "
                     "not fail CI.")
    if warnings:
        lines.append("")
    for name in ("passing", "failing"):
        group = report["groups"][name]
        wall, queue = group["wall_seconds"], group["queue_seconds"]
        lines += [
            f"#### {name.capitalize()} runs ({group['runs']})",
            "",
            f"Wall p50 {_seconds(wall['p50'])}, p95 {_seconds(wall['p95'])} "
            f"(n={wall['n']}); "
            f"queue p50 {_seconds(queue['p50'])}, p95 {_seconds(queue['p95'])} "
            f"(n={queue['n']}). "
            "Per-job wait includes dependency (`needs`) wait, not only "
            "runner queueing.",
            "",
            "| Job | Exec n | Execution p50 | Execution p95 | Wait n | Wait p50 | Wait p95 |",
            "|---|---:|---:|---:|---:|---:|---:|",
        ]
        for job, values in group["jobs"].items():
            execution, waiting = values["execution_seconds"], values["wait_seconds"]
            lines.append(
                f"| {job.replace('|', chr(92) + '|')} | {execution['n']} | "
                f"{_seconds(execution['p50'])} | {_seconds(execution['p95'])} | "
                f"{waiting['n']} | {_seconds(waiting['p50'])} | "
                f"{_seconds(waiting['p95'])} |")
        lines += ["", "Step buckets are total runner-seconds across jobs, "
                  "not wall time:", "",
                  "| Bucket | n | p50 | p95 |", "|---|---:|---:|---:|"]
        for bucket, values in group["step_runner_seconds"].items():
            lines.append(f"| {bucket} | {values['n']} | "
                         f"{_seconds(values['p50'])} | "
                         f"{_seconds(values['p95'])} |")
        lines.append("")
    return "\n".join(lines)


def _retry_delay(error: urllib.error.HTTPError) -> float | None:
    """Seconds to wait before one retry, or None to fail fast."""
    if error.code >= 500:
        return 0.0
    headers = error.headers or {}
    retry_after = headers.get("Retry-After")
    rate_limited = error.code == 429 or (
        error.code == 403 and (retry_after is not None
                               or headers.get("X-RateLimit-Remaining") == "0"))
    if not rate_limited:
        return None
    try:
        return min(max(float(retry_after), 0.0), 60.0)
    except (TypeError, ValueError):
        return 1.0


def get_json(url: str, token: str) -> dict:
    headers = {"Accept": "application/vnd.github+json",
               "User-Agent": "chronoverse-ci-timings"}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    request = urllib.request.Request(url, headers=headers)
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.load(response)
    except urllib.error.HTTPError as error:
        delay = _retry_delay(error)
        if delay is None:
            raise
        # One retry: an API hiccup or transient rate limit should not
        # turn the weekly report, or a pull request touching this
        # code, red. A second failure is reported honestly.
        time.sleep(delay)
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.load(response)
    except (urllib.error.URLError, TimeoutError, http.client.HTTPException,
            OSError):
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.load(response)


def fetch_runs(repo: str, workflow: str, limit: int, token: str) -> list[dict]:
    runs = []
    page = 1
    while len(runs) < limit:
        url = (f"https://api.github.com/repos/{repo}/actions/workflows/"
               f"{workflow}/runs?event=pull_request&per_page=100&page={page}")
        payload = get_json(url, token)
        batch = payload.get("workflow_runs", [])
        if not batch:
            break
        runs.extend(batch[:limit - len(runs)])
        if len(batch) < 100 and len(runs) >= payload.get("total_count", 0):
            break
        page += 1
    dropped = {"rerun": 0, "unfinished": 0, "cancelled": 0, "other": 0}
    for run in runs:
        if not run.get("id") or not _run_group(run, dropped):
            run["jobs"] = []
            continue
        jobs = []
        page = 1
        while True:
            url = (f"https://api.github.com/repos/{repo}/actions/runs/"
                   f"{run['id']}/jobs?per_page=100&page={page}")
            payload = get_json(url, token)
            batch = payload.get("jobs", [])
            jobs.extend(batch)
            if len(batch) < 100 or len(jobs) >= payload.get("total_count", len(jobs) + 1):
                break
            page += 1
        run["jobs"] = jobs
    return runs


def _budget(value: str) -> float:
    number = float(value)
    if not math.isfinite(number) or number <= 0:
        raise argparse.ArgumentTypeError("must be a positive finite number")
    return number


def _positive(value: str) -> int:
    number = int(value)
    if number < 1:
        raise argparse.ArgumentTypeError("must be at least 1")
    return number


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", required=True)
    parser.add_argument("--workflow", default="ci.yaml")
    parser.add_argument("--limit", type=_positive, default=150)
    parser.add_argument("--budget-p50", type=_budget, default=450)
    parser.add_argument("--budget-p95", type=_budget, default=700)
    parser.add_argument("--json-output", type=Path, required=True)
    parser.add_argument("--summary-file", type=Path)
    args = parser.parse_args(argv)

    token = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN", "")
    report = summarize(fetch_runs(args.repo, args.workflow, args.limit, token))
    warnings = budget_warnings(report, args.budget_p50, args.budget_p95)
    report.update({"repo": args.repo, "workflow": args.workflow,
                   "limit": args.limit,
                   "generated_at": datetime.now(timezone.utc).isoformat(),
                   "budget_seconds": {"p50": args.budget_p50,
                                      "p95": args.budget_p95},
                   "budget_warnings": warnings})
    args.json_output.parent.mkdir(parents=True, exist_ok=True)
    args.json_output.write_text(json.dumps(report, indent=2) + "\n",
                                encoding="utf-8")
    text = markdown(report, warnings)
    if args.summary_file:
        with args.summary_file.open("a", encoding="utf-8") as summary:
            summary.write(text)
    print(text)
    for warning in warnings:
        print(f"::warning title=CI timing budget::{warning}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
