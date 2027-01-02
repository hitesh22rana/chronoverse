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
    starts = [(index, match.group(1)) for index, line in enumerate(lines)
              if (match := re.match(r'''  ["']?([A-Za-z_][A-Za-z0-9_-]*)["']?\s*:(\s|$)''', line))]
    blocks = {}
    for position, (index, name) in enumerate(starts):
        end = starts[position + 1][0] if position + 1 < len(starts) else len(lines)
        blocks[name] = "\n".join(lines[index:end])
    return blocks


def uncovered(text: str) -> list[str]:
    missing = []
    for name, block in job_blocks(text).items():
        if name in RELEASE or name in EXEMPT:
            continue
        code = "\n".join(line for line in block.splitlines()
                         if not line.strip().startswith("#"))
        steps = re.findall(r"^\s*- name: (.+)$", code, re.MULTILINE)
        reporter = code.rsplit("- name: Report failure", 1)[-1]
        upload = reporter.rsplit("- name: Upload failure report", 1)[-1]
        reporter = reporter.split("- name: Upload failure report", 1)[0]
        trailing = re.search(r"^\s*- (?:name:|run:|uses:)", upload,
                             re.MULTILINE)
        if (not re.search(r"python (\.\./)?scripts/ci/failure_report\.py",
                          reporter)
                or steps[-2:] != ["Report failure", "Upload failure report"]
                or trailing is not None
                or "if: ${{ failure() || cancelled() }}" not in reporter
                or "if: ${{ failure() || cancelled() }}" not in upload
                or "uses: actions/upload-artifact" not in upload):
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
             "        run: python scripts/ci/failure_report.py\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
             "      - name: Later step\n        run: true\n"),
            # Reporter condition weakened to success().
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ success() }}\n"
             "        run: python scripts/ci/failure_report.py\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"),
            # Upload condition weakened or removed.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py\n"
             "      - name: Upload failure report\n"
             "        if: ${{ success() }}\n"
             "        uses: actions/upload-artifact@v7\n"),
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py\n"
             "      - name: Upload failure report\n"
             "        uses: actions/upload-artifact@v7\n"),
            # Unnamed step after the upload.
            ("jobs:\n  lint:\n    steps:\n"
             "      - name: Report failure\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        run: python scripts/ci/failure_report.py\n"
             "      - name: Upload failure report\n"
             "        if: ${{ failure() || cancelled() }}\n"
             "        uses: actions/upload-artifact@v7\n"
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
             "        uses: actions/upload-artifact@v7\n"),
        ):
            self.assertEqual(len(uncovered(text)), 1, text)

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
