"""Every non-release CI job reports failures in a structured form.

A job added without the failure reporter, or a reporter step deleted,
fails here instead of silently returning to raw-log-only failures.
Exemptions name the reason: release jobs run only on tags, the coverage
job already publishes a structured report, and integration-complete is
a single test command over shard results.
"""

from pathlib import Path
import re
import unittest

ROOT = Path(__file__).resolve().parents[2]
EXEMPT = {"coverage", "integration-complete"}
# Release jobs are exempt by explicit name, not by prefix: a future
# non-release job must not inherit the exemption by naming alone.
RELEASE = {
    "release-users-service", "release-workflows-service",
    "release-jobs-service", "release-notifications-service",
    "release-analytics-service", "release-scheduling-worker",
    "release-workflow-worker", "release-execution-worker",
    "release-runtime-agent", "release-database-migration",
    "release-joblogs-processor", "release-analytics-processor",
    "release-outbox-relay", "release-server", "release-dashboard",
}


def job_blocks(text: str) -> dict[str, str]:
    lines = text.splitlines()
    jobs_at = lines.index("jobs:")
    lines = lines[jobs_at + 1:]
    # Job indent is derived from the first job key, so a validly
    # reindented jobs mapping does not make every job invisible.
    indent = None
    for line in lines:
        if line.strip() and not line.strip().startswith("#"):
            indent = line[:len(line) - len(line.lstrip())]
            break
    if indent is None:
        return {}
    pattern = (rf'''{re.escape(indent)}["']?([A-Za-z_][A-Za-z0-9_-]*)["']?'''
               r'''\s*:(\s|$)''')
    starts = [(index, match.group(1)) for index, line in enumerate(lines)
              if (match := re.match(pattern, line))]
    blocks = {}
    for position, (index, name) in enumerate(starts):
        end = starts[position + 1][0] if position + 1 < len(starts) else len(lines)
        blocks[name] = "\n".join(lines[index:end])
    return blocks


def _working_directory(text: str) -> str | None:
    """Effective defaults working directory in a workflow or job text."""
    flow = re.search(r"defaults:\s*\{[^}]*working-directory:\s*([^,}]+)",
                     text)
    if flow:
        return flow.group(1).strip().strip("'\"")
    block = re.search(
        r"^\s*defaults:\n(?:.*\n)*?\s*working-directory: (.+)$",
        text, re.MULTILINE)
    return block.group(1).strip().strip("'\"") if block else None


REPRO = {
    "lint": "make lint", "build": "make build/all",
    "proto-generated": "make generate", "test": "make test/short",
    "integration": "make test/integration",
    "dashboard": "cd dashboard && npm run test:coverage",
    "static-site": "cd static && npm run check",
}
LOGS = {"test": "target/unit-tests.log",
        "integration": "target/integration-tests.log"}


def _expected_lines(name: str, inline: bool) -> list[tuple[int, str]]:
    """Exact invocation lines, continuations included.

    Line structure is part of the command: a folded run block made
    literal, or a deleted continuation backslash, runs the reporter
    without its remaining arguments, so whitespace-normalized
    comparison would miss exactly that accident.
    """
    sha = '--sha "$GITHUB_SHA"'
    repro = f'--repro "{REPRO[name]}"'
    output = f"--json-output target/failure-{name}.json"
    summary = '--summary-file "$GITHUB_STEP_SUMMARY"'
    if name not in LOGS:
        if name in ("dashboard", "static-site"):
            lines = [f"--job {name}", sha, repro, output, summary]
        else:
            lines = [f"--job {name}", f"{sha} {repro}", output, summary]
        return [(0, line) for line in lines]
    if name == "test":
        head = [(0, "--job test \\"), (2, f"{sha} {repro} \\")]
    else:
        head = [(0, "--job integration --verbose \\"),
                (2, f'--shard "$SHARD" {sha} \\'), (2, f"{repro} \\")]
    if inline:
        return head + [
            (2, f'--exit-code "$status" --log {LOGS[name]} \\'),
            (2, f"{output} \\"), (2, f"{summary} \\"),
            (2, '|| echo "::warning title=Failure reporter::'
                'failure_report.py failed; the original test '
                'result stands"'),
            (0, 'exit "$status"')]
    return head + [(2, f"--log {LOGS[name]} \\"), (2, f"{output} \\"),
                   (2, summary), (-2, "fi")]


def _invocations_ok(name: str, code: str) -> bool:
    """Every failure_report.py invocation matches its expected form.

    The invocations are fully determined by job name and position
    (inline with the original exit code, then fallback, for test
    and integration; once elsewhere), so they are compared exactly,
    line structure included, rather than parsed. A stray token, an
    emptied value, a renamed or duplicated argument, a copy-pasted
    block with one value not updated, a folded block made literal,
    or a deleted continuation all fail closed. A new job must add
    a REPRO entry, which is the conscious decision this guard
    exists to force.
    """
    if name not in REPRO:
        return False
    invocations = re.findall(
        r"^( *)python scripts/ci/failure_report\.py(?=\s|$)"
        r"(.*?)(?=^\s*- name:|\Z)",
        code, re.MULTILINE | re.DOTALL)
    if len(invocations) != (2 if name in LOGS else 1):
        return False
    for position, (indent, invocation) in enumerate(invocations):
        inline = name in LOGS and position == 0
        # Internal blank and comment lines are part of the command:
        # a blank line in a folded block splits it, a comment line
        # comments out the remaining arguments. Relative indentation
        # and trailing whitespace are part of it too: a more-indented
        # folded line is preserved as a separate command, and a space
        # after a continuation backslash escapes the space instead.
        # Only trailing blank lines before the next step are trimmed.
        lines = invocation.splitlines()
        while lines and not lines[-1].strip():
            lines.pop()
        expected = [
            (" " if index == 0 else indent + " " * relative) + text
            if relative >= 0 else indent[:relative] + text
            for index, (relative, text)
            in enumerate(_expected_lines(name, inline))]
        if lines != expected:
            return False
    # The reporter step form is part of the command: folded scalar
    # for the single-invocation jobs, literal block with the exact
    # fallback opening condition for test and integration.
    reporter = code.rsplit("- name: Report failure", 1)[-1]
    reporter = reporter.split("- name: Upload failure report", 1)[0]
    if name in LOGS:
        opening = f"if [ ! -f target/failure-{name}.json ]; then"
        if not re.search(r"^\s*run: \|\s*$", reporter, re.MULTILINE) \
                or opening not in reporter:
            return False
    elif not re.search(
            r"^\s*run: >-\n\s*python scripts/ci/failure_report\.py",
            reporter, re.MULTILINE):
        # A comment or echo line before a folded invocation folds
        # the whole invocation into that line.
        return False
    # A working directory on any step containing an invocation
    # resolves the script, log and output paths under it.
    for step in re.split(r"(?m)^\s*- name: ", code)[1:]:
        if "scripts/ci/failure_report.py" not in step:
            continue
        directory = re.search(r"^\s*working-directory: (.+)$", step,
                              re.MULTILINE)
        if directory and directory.group(1).strip().strip("'\"") != \
                "${{ github.workspace }}":
            return False
    return True


def uncovered(text: str) -> list[str]:
    blocks = job_blocks(text)
    if not blocks:
        return ["<no jobs>"]
    workflow_default = _working_directory(text.split("jobs:", 1)[0])
    missing = []
    for name, block in blocks.items():
        if name in RELEASE or name in EXEMPT:
            continue
        code = "\n".join(line for line in block.splitlines()
                         if not line.strip().startswith("#"))
        steps = re.findall(r"^\s*- name: (.+)$", code, re.MULTILINE)
        reporter = code.rsplit("- name: Report failure", 1)[-1]
        upload = reporter.rsplit("- name: Upload failure report", 1)[-1]
        reporter = reporter.split("- name: Upload failure report", 1)[0]
        # Any step entry after the upload, whatever its first key or
        # style, can fail unreported. The step indent is derived from
        # the upload step itself; nested list items sit deeper.
        upload_step = re.search(r"^( *)- name: Upload failure report$",
                                code, re.MULTILINE)
        indent = upload_step.group(1) if upload_step else "      "
        trailing = re.search(rf"^{indent}- ", upload, re.MULTILINE)
        condition = r"^\s*if: \$\{\{ failure\(\) \|\| cancelled\(\) \}\}\s*$"
        output = re.search(r"--json-output (\S+)", reporter)
        # The upload must read the exact file the reporter writes, as
        # its own path line or list item, not as a substring of a
        # longer path or the artifact name.
        uploaded = output is not None and re.search(
            rf"^\s*(?:path:|- )?\s*{re.escape(output.group(1))}\s*$",
            upload, re.MULTILINE) is not None
        # The reporter must run at the workspace root: an effective
        # defaults working directory (workflow or job, block or flow
        # style) other than the workspace needs an explicit override,
        # and a reporter-step working directory must be the workspace.
        effective = _working_directory(code) or workflow_default
        override = re.search(
            r"^\s*working-directory: (.+)$", reporter, re.MULTILINE)
        override_value = (override.group(1).strip().strip("'\"")
                          if override else None)
        working_dir_ok = (
            (override_value is None
             and effective in (None, "${{ github.workspace }}"))
            or override_value == "${{ github.workspace }}")
        if (steps[-2:] != ["Report failure", "Upload failure report"]
                or trailing is not None
                or not re.search(condition, reporter, re.MULTILINE)
                or not re.search(condition, upload, re.MULTILINE)
                or not re.search(
                    r"^\s*uses: actions/upload-artifact(?=@|\s|$)",
                    upload, re.MULTILINE)
                or not uploaded
                or not _invocations_ok(name, block)
                or not working_dir_ok):
            missing.append(name)
    return sorted(missing)


class WorkflowGuardTests(unittest.TestCase):
    def test_every_non_release_job_reports_failures(self):
        text = (ROOT / ".github/workflows/ci.yaml").read_text(encoding="utf-8")
        self.assertEqual(uncovered(text), [])

    def test_guard_catches_a_job_without_the_reporter(self):
        text = ("jobs:\n  lint:\n    steps: []\n"
                "  release-server:\n    steps: []\n")
        self.assertEqual(uncovered(text), ["lint"])

    def test_guard_catches_silent_holes(self):
        for text in (
            "jobs:\n  _new:\n    steps: []\n",
            'jobs:\n  "new-job":\n    steps: []\n',
            "jobs:\n  new: {uses: ./.github/workflows/x.yaml}\n",
            "jobs:\n  lint:\n    # failure_report.py\n    steps: []\n",
            "jobs:\n  lint:\n    steps:\n      - run: python failure_report.py\n",
            "jobs:\n  'new-job':\n    steps: []\n",
            "jobs:\n  new-job :\n    steps: []\n",
            # A non-release job does not inherit exemption by prefix.
            "jobs:\n  release-checks:\n    steps: []\n",
            # Reporter present but not last: later step failures
            # would go unreported.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"
             "      - name: Later step\n        run: true\n"),
            # Reporter condition weakened to success().
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ success() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            # Upload condition weakened or removed.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ success() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            # Unnamed step after the upload.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"
             "      - run: true\n"),
            # Reporter command only echoed in an earlier step.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Echo\n"
             "        run: echo python scripts/ci/failure_report.py\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: true\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            # Echo or comment inside the reporter step itself.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: echo python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: true # python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            # Trailing step with id first, and flow style.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"
             "      - id: later\n        run: true\n"),
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"
             "      - {run: true}\n"),
            # Reporter writes a different file than the upload reads.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/other.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            # Upload path is a longer path containing the output name.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json.bak}\n"),
            # Lookalike action and script names.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact-evil@v7\n"
             "        with: {path: target/f.json}\n"),
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py.bak --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            # Required reporter argument removed.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            # Job defaults working directory without reporter override.
            ("jobs:\n  lint:\n    defaults:\n      run:\n"
             "        working-directory: dashboard\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "        with: {path: target/f.json}\n"),
            # Four-space step indent with unnamed trailing step.
            ("jobs:\n  lint:\n    steps:\n"
             "    - name: Report failure\n"
             "      if: ${{ failure() || cancelled() }}\n"
             "      run: python scripts/ci/failure_report.py --job lint --sha x --repro make --json-output target/f.json\n"
             "    - name: Upload failure report\n"
             "      if: ${{ failure() || cancelled() }}\n"
             "      uses: actions/upload-artifact@v7\n"
             "      with: {path: target/f.json}\n"
             "    - run: true\n"),
        ):
            self.assertEqual(len(uncovered(text)), 1, text)

    def test_real_workflow_mutations_caught(self):
        text = (ROOT / ".github/workflows/ci.yaml").read_text(
            encoding="utf-8")
        mutations = [
            # --shard must not mask a deleted --sha.
            text.replace('--shard "$SHARD" --sha "$GITHUB_SHA"',
                         '--shard "$SHARD"', 1),
            text.replace("--job lint", "--jobs lint", 1),
            text.replace('--log target/unit-tests.log', '--log-file x', 1),
            # Inline primary reporter loses --verbose or --log.
            text.replace("--job integration --verbose", "--job integration", 1),
            text.replace("--log target/integration-tests.log", "", 1),
            # Duplicate --json-output redirects the report.
            text.replace("--json-output target/failure-lint.json",
                         "--json-output target/failure-lint.json "
                         "--json-output target/other.json", 1),
            # Working-directory siblings.
            text.replace("working-directory: dashboard",
                         "working-directory: ${{ github.workspace }}/dashboard", 1)
                .replace("working-directory: ${{ github.workspace }}\n", "", 1),
            "defaults:\n  run:\n    working-directory: dashboard\n" + text,
            text.replace("- name: Report failure\n        if:",
                         "- name: Report failure\n"
                         "        working-directory: dashboard\n        if:", 1),
            # Whole jobs mapping reindented, reporter deleted in lint.
            "\n".join("  " + line if line.startswith("  ") else line
                      for line in text.splitlines())
                .replace("python scripts/ci/failure_report.py --job lint",
                         "true", 1),
        ]
        mutations += [
            text.replace('--summary-file "$GITHUB_STEP_SUMMARY"', "", 1),
            text.replace('--shard "$SHARD"', "", 1),
            text.replace('--exit-code "$status"', "", 1),
            text.replace("--job lint", "--job lint --bogus x", 1),
            text.replace("--job lint", "--job lint --verbose=true", 1),
            text.replace("--job lint", "--job build", 1),
            text.replace("--log target/unit-tests.log",
                         "--log target/unit-test.log", 1),
            # Whole inline invocation deleted from the test job.
            text.replace(
                "          python scripts/ci/failure_report.py --job test \\\n"
                '            --sha "$GITHUB_SHA" --repro "make test/short" \\\n'
                '            --exit-code "$status" --log target/unit-tests.log \\\n'
                "            --json-output target/failure-test.json \\\n"
                '            --summary-file "$GITHUB_STEP_SUMMARY" \\\n',
                "", 1),
            # Working directory on the step carrying the inline reporter.
            text.replace("- name: Run tests\n        shell: bash",
                         "- name: Run tests\n"
                         "        working-directory: dashboard\n"
                         "        shell: bash", 1),
        ]
        mutations += [
            text.replace("--job lint", "--job lint extra", 1),
            text.replace("--job lint", "--job lint -x", 1),
            text.replace('--sha "$GITHUB_SHA"', '--sha ""', 1),
            text.replace('--sha "$GITHUB_SHA"', '--sha "$GITHUB_REF"', 1),
            text.replace('--shard "$SHARD"', '--shard "$MATRIX"', 1),
            text.replace('--exit-code "$status"', "--exit-code 0", 1),
            text.replace('--repro "make lint"', '--repro "make build/all"', 1),
            text.replace("--json-output target/failure-test.json",
                         "--json-output target/other.json", 1),
        ]
        mutations += [
            text.replace("run: >-", "run: |", 1),
            text.replace("--job test \\\n", "--job test\n", 1),
            text.replace("python scripts/ci/failure_report.py",
                         "python ../scripts/ci/failure_report.py", 1),
            text.replace("if [ ! -f target/failure-test.json ]",
                         "if [ -f target/failure-test.json ]", 1),
        ]
        mutations += [
            text.replace("--job lint\n          --sha",
                         "--job lint\n\n          --sha", 1),
            text.replace("--job lint\n          --sha",
                         "--job lint\n          # report it\n          --sha", 1),
            text.replace("--job test \\\n            --sha",
                         "--job test \\\n\n            --sha", 1),
        ]
        mutations += [
            text.replace("run: >-\n          python",
                         "run: >-\n          # report failure\n          python", 1),
            text.replace("run: >-\n          python",
                         "run: >-\n          echo reporting\n          python", 1),
            text.replace("\n          --sha", "\n            --sha", 1),
            text.replace("--job test \\\n", "--job test \\ \n", 1),
            text.replace("--job test \\\n", "--job test \\t\n", 1),
        ]
        for mutated in mutations:
            self.assertNotEqual(uncovered(mutated), [], mutated[:200])

    def test_timings_workflow_is_off_the_pr_critical_path(self):
        text = (ROOT / ".github/workflows/ci-timings.yaml").read_text(
            encoding="utf-8")
        self.assertIn("schedule:", text)
        self.assertIn("workflow_dispatch:", text)
        self.assertIn("actions: read", text)
        # Pull requests only run it when the timings code itself changes.
        self.assertIn("paths:", text)
        self.assertIn("scripts/ci/**", text)
        self.assertIn(".github/workflows/ci-timings.yaml", text)


if __name__ == "__main__":
    unittest.main()
