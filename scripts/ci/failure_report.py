#!/usr/bin/env python3
"""Turn a failed CI job log into a structured, agent-readable report.

The reporter only describes a failure; it never decides the job result.
Callers preserve the original command exit code, so a reporter crash
cannot turn a red job green.
"""

from __future__ import annotations

import argparse
import bisect
import json
import os
from pathlib import Path
import re

SCHEMA_VERSION = 1
TEST_FAILURE = re.compile(r"^\s*--- FAIL: (\S+)")
PANIC = re.compile(r"^(panic|fatal error): (.+)")
DATA_RACE = re.compile(r"^WARNING: DATA RACE")
BUILD_ERROR = re.compile(r"^([^\s:]+\.go):(\d+)(?::\d+)?: (.+)")
PACKAGE_RESULT = re.compile(r"^(ok|FAIL)\s+(\S+)\s+(\d+(?:\.\d+)?)s(?:\s|$)")
PACKAGE_FAILURE = re.compile(r"^FAIL\s+(\S+)(?:\s+\[([^\]]+)\])?\s*$")
PACKAGE_UNTIMED = re.compile(
    r"^(?:ok|\?)\s+\S+\s+(?:\(cached\)|\[no test files\])"
    r"(?:\s+coverage:.*)?\s*$")
LOCATION = re.compile(r"(?<![\w./\-])([A-Za-z0-9_.\-/]+\.go):(\d+)\b")


def _is_boundary(line: str) -> bool:
    stripped = line.lstrip()
    return (stripped.startswith(("=== RUN", "=== CONT", "=== NAME",
                                  "=== PAUSE", "--- PASS", "--- SKIP",
                                  "--- FAIL", "--- BENCH",
                                  "=================="))
            or DATA_RACE.match(line) is not None
            or PANIC.match(line) is not None
            or BUILD_ERROR.match(line) is not None
            or PACKAGE_RESULT.match(line) is not None
            or PACKAGE_FAILURE.match(line) is not None
            or PACKAGE_UNTIMED.match(line) is not None)


def _relative(path: str | None, workspace: str) -> str | None:
    """Map a runner-absolute path to a repo path GitHub can annotate."""
    if path is None:
        return None
    proven = False
    if workspace and path.startswith(workspace.rstrip("/") + "/"):
        path = path[len(workspace.rstrip("/")) + 1:]
        proven = True
    if path.startswith("./"):
        path = path[2:]
        proven = True
    # A basename or parent-relative path cannot be resolved to a repo
    # file by GitHub; annotating it would point nowhere.
    parts = path.split("/")
    if len(parts) < 2 or any(part in ("", ".", "..") for part in parts):
        return None
    if not proven and ("." in parts[0] or parts[0] in {"testing", "runtime"}):
        return None
    return path


def _location(lines: list[str], index: int, forward: bool,
              verbose: bool = False,
              workspace: str = "") -> tuple[str, int] | None:
    if forward:
        window = []
        for line in lines[index:index + 31]:
            if window and _is_boundary(line):
                break
            window.append(line)
    elif verbose:
        # Verbose output puts the location before --- FAIL, bounded by
        # the previous test boundary however long the test ran. A
        # missing location beats a wrong one.
        window = []
        owner = None
        for at in range(index - 1, -1, -1):
            line = lines[at]
            if _is_boundary(line):
                owner = re.match(r"^\s*=== (?:RUN|CONT|NAME)\s+(\S+)", line)
                break
            window.append(line)
        if not owner or owner[1] != TEST_FAILURE.match(lines[index])[1]:
            return None
    else:
        # Non-verbose unit output puts the location after --- FAIL,
        # bounded by the next test boundary.
        window = []
        for line in lines[index + 1:index + 31]:
            if _is_boundary(line):
                break
            window.append(line)
    for line in window:
        for match in LOCATION.finditer(line):
            path = match.group(1)
            # Panic and race frames are absolute or module paths; a
            # relative frame there is stdlib (testing/testing.go),
            # not a repo file. Test-failure locations are repo
            # relative. Either way, scanning continues past frames
            # that cannot become an annotation, using the same
            # predicate that relativizes the result.
            if forward and not (workspace and path.startswith(
                    workspace.rstrip("/") + "/")):
                continue
            relative = _relative(path, workspace)
            number = match.group(2)
            if relative is None or len(number) > 9 or int(number) == 0:
                continue
            return relative, int(number)
    return None


def _excerpt(lines: list[str], index: int) -> str:
    before = [line[:200] for line in lines[max(0, index - 5):index]]
    after = [line[:200] for line in lines[index + 1:index + 6]]
    return "\n".join(before + [lines[index][:500]] + after)


def _failure(kind: str, name: str, lines: list[str], index: int,
             location: tuple[str, int] | None) -> dict:
    return {
        "kind": kind,
        "name": name[:500],
        "file": location[0] if location else None,
        "line": location[1] if location else None,
        "excerpt": _excerpt(lines, index),
    }


def parse_log(text: str, verbose: bool = False,
              workspace: str = "") -> tuple[list[dict], list[dict]]:
    """Extract failures and completed package timings from a go test log.

    The caller states whether the log is verbose (go test -v): sniffing
    for === RUN misattributes locations when a non-verbose log merely
    contains that text in test output.
    """
    lines = text.splitlines()
    failures = []
    slowest = []
    failed_packages = []
    _failure_indexes = []
    for index, line in enumerate(lines):
        result = PACKAGE_RESULT.match(line)
        if result:
            slowest.append({"package": result.group(2),
                            "seconds": float(result.group(3))})
            if result.group(1) == "FAIL":
                failed_packages.append((index, result.group(2)))
        test = TEST_FAILURE.match(line)
        if test:
            failures.append(_failure("test_failure", test.group(1), lines,
                                     index, _location(lines, index, False, verbose, workspace)))
            _failure_indexes.append(index)
            continue
        if DATA_RACE.match(line):
            failures.append(_failure("data_race", "WARNING: DATA RACE",
                                     lines, index,
                                     _location(lines, index, True, workspace=workspace)))
            _failure_indexes.append(index)
            continue
        panic = PANIC.match(line)
        if panic:
            kind = "timeout" if "test timed out" in panic.group(2) else "panic"
            # A timeout dump's first workspace frame is TestMain, not
            # the stuck test; a missing location beats a wrong one.
            location = (None if kind == "timeout"
                        else _location(lines, index, True, workspace=workspace))
            failures.append(_failure(kind, panic.group(2), lines, index,
                                     location))
            _failure_indexes.append(index)
            continue
        build = BUILD_ERROR.match(line)
        if build:
            path = _relative(build.group(1), workspace)
            number = build.group(2)
            location = ((path, int(number)) if path and len(number) <= 9
                        and int(number) > 0 else None)
            failures.append(_failure(
                "build_error", build.group(3), lines, index, location))
            _failure_indexes.append(index)
            continue
        package = PACKAGE_FAILURE.match(line)
        if package and not result:
            failures.append(_failure("package_failure", package.group(1),
                                     lines, index, None))
            _failure_indexes.append(index)
    # A failed package with no parsed failure in its segment (TestMain
    # exit, binary crash) still gets a structured entry, even when
    # another package produced a parsed failure.
    boundaries = [-1] + [i for i, line in enumerate(lines)
                         if PACKAGE_RESULT.match(line)
                         or PACKAGE_FAILURE.match(line)
                         or PACKAGE_UNTIMED.match(line)]
    parsed_indexes = list(_failure_indexes)
    for index, package in failed_packages:
        start = boundaries[bisect.bisect_left(boundaries, index) - 1]
        first = bisect.bisect_right(parsed_indexes, start)
        if first >= len(parsed_indexes) or parsed_indexes[first] >= index:
            failures.append(_failure("package_failure", package, lines,
                                     index, None))
            _failure_indexes.append(index)
    # Parent and subtest both print --- FAIL; count the leaf only,
    # scoped to the package segment so a same-named test in another
    # package is not dropped.
    ancestors = set()
    for failure, at in zip(failures, _failure_indexes):
        if failure["kind"] != "test_failure":
            continue
        parts = failure["name"].split("/")
        segment = bisect.bisect_right(boundaries, at)
        for depth in range(1, len(parts)):
            ancestors.add((segment, "/".join(parts[:depth])))
    paired = [(at, f) for f, at in zip(failures, _failure_indexes) if not (
        f["kind"] == "test_failure"
        and (bisect.bisect_right(boundaries, at), f["name"]) in ancestors)]
    failures = [f for _, f in sorted(paired, key=lambda pair: pair[0])]
    slowest.sort(key=lambda row: row["seconds"], reverse=True)
    return failures, slowest[:10]


def build_report(job: str, shard: str, sha: str, repro: str,
                 exit_code: int | None, text: str, max_annotations: int,
                 workspace: str = "", verbose: bool = False) -> dict:
    failures, slowest = parse_log(text, verbose, workspace)
    max_annotations = min(max_annotations, 10)
    return {
        "schema_version": SCHEMA_VERSION,
        "job": job,
        "shard": shard or None,
        "sha": sha,
        "repro": repro,
        "exit_code": exit_code,
        "failure_count": len(failures),
        "annotations_truncated": max(0, len(failures) - max_annotations),
        "failures_truncated": max(0, len(failures) - 200),
        "max_annotations": max_annotations,
        "failures": failures[:200],
        "slowest_packages": slowest,
    }


def _escape_data(value: str) -> str:
    return value.replace("%", "%25").replace("\r", "%0D").replace("\n", "%0A")


def _escape_property(value: str) -> str:
    return _escape_data(value).replace(":", "%3A").replace(",", "%2C")


def annotations(report: dict) -> list[str]:
    title = _escape_property(f"{report['job']} failure")
    if not report["failures"]:
        code = (f" with exit code {report['exit_code']}"
                if report["exit_code"] is not None else "")
        message = _escape_data(
            f"Job failed{code}. Reproduce locally: {report['repro']}")
        return [f"::error title={title}::{message}"]
    lines = []
    for failure in report["failures"][:report["max_annotations"]]:
        properties = f"title={title}"
        if failure["file"]:
            properties = (f"file={_escape_property(failure['file'])},"
                          f"line={failure['line']},{properties}")
        message = _escape_data(
            f"{failure['kind']}: {failure['name']}\n"
            f"Reproduce locally: {report['repro']}\n{failure['excerpt']}")
        lines.append(f"::error {properties}::{message}")
    return lines


def _cell(value: str) -> str:
    # Underscore is a word character but also markdown emphasis, so it
    # is encoded like every other formatting character.
    return re.sub(r"[^\w .-]|_", lambda m: f"&#{ord(m[0])};", value)


def markdown(report: dict) -> str:
    shard = f" ({_cell(report['shard'])})" if report["shard"] else ""
    code = (f"Exit code {report['exit_code']} at"
            if report["exit_code"] is not None else "Failed at")
    lines = [
        f"### Failure report: {_cell(report['job'])}{shard}",
        "",
        # HTML code, not a markdown code span: entities inside a code
        # span render literally, so `cd dashboard && ...` would show
        # its encoded ampersands instead of the command.
        f"{code} <code>{_cell(report['sha'])}</code>. "
        f"Reproduce locally: <code>{_cell(report['repro'])}</code>",
        "",
    ]
    if report["failures"]:
        lines += ["| Kind | Failure | Location |", "|---|---|---|"]
        for failure in report["failures"][:report["max_annotations"]]:
            name = _cell(failure["name"])
            location = (_cell(f"{failure['file']}:{failure['line']}")
                        if failure["file"] else "")
            lines.append(f"| {failure['kind']} | {name} | {location} |")
        if report["annotations_truncated"]:
            in_json = min(report["failure_count"], 200)
            lines.append(f"\n{report['annotations_truncated']} more failures "
                         f"beyond the annotation cap; {in_json} failures "
                         "are in the JSON report"
                         + (f", {report['failures_truncated']} more only "
                            "in the full log."
                            if report["failures_truncated"] else "."))
    else:
        lines.append("No structured failure was parsed. See the Actions job log.")
    if report["slowest_packages"]:
        lines += ["", "Slowest completed packages:", "",
                  "| Package | Elapsed |", "|---|---:|"]
        for row in report["slowest_packages"]:
            package = _cell(row["package"])
            lines.append(f"| {package} | {row['seconds']}s |")
    return "\n".join(lines) + "\n"


def _positive(value: str) -> int:
    number = int(value)
    if number < 1:
        raise argparse.ArgumentTypeError("must be at least 1")
    return number


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--job", required=True)
    parser.add_argument("--shard", default="")
    parser.add_argument("--sha", required=True)
    parser.add_argument("--repro", required=True)
    parser.add_argument("--exit-code", type=int)
    parser.add_argument("--log", type=Path)
    parser.add_argument("--verbose", action="store_true",
                        help="log came from go test -v")
    parser.add_argument("--json-output", type=Path, required=True)
    parser.add_argument("--summary-file", type=Path)
    # GitHub displays at most 10 error annotations per step.
    parser.add_argument("--max-annotations", type=_positive, default=10)
    args = parser.parse_args(argv)

    text = ""
    if args.log and args.log.exists():
        text = args.log.read_text(encoding="utf-8", errors="replace")
    report = build_report(args.job, args.shard, args.sha, args.repro,
                          args.exit_code, text, args.max_annotations,
                          os.environ.get("GITHUB_WORKSPACE", ""),
                          args.verbose)
    report.update({"run_id": os.environ.get("GITHUB_RUN_ID"),
                   "run_attempt": os.environ.get("GITHUB_RUN_ATTEMPT")})
    args.json_output.parent.mkdir(parents=True, exist_ok=True)
    temporary = args.json_output.with_suffix(".json.tmp")
    temporary.write_text(json.dumps(report, indent=2) + "\n",
                         encoding="utf-8")
    temporary.replace(args.json_output)
    if args.summary_file:
        try:
            with args.summary_file.open("a", encoding="utf-8") as summary:
                summary.write(markdown(report))
        except OSError:
            print("::warning title=Failure reporter::Could not write the job summary")
    for line in annotations(report):
        print(line)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
