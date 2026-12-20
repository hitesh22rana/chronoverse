"""Contracts for the CI workflow's coverage job boundary.

The CRAP report check is required for merging, and GitHub can treat a
skipped required check as satisfying branch protection. The coverage job
therefore has to run, and fail itself, when a prerequisite job fails or is
skipped, instead of being skipped along with it. These tests pin that
structure and execute the prerequisite gate script the workflow carries.
"""

import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
PREREQUISITES = ("test", "integration", "dashboard", "static-site")


def coverage_job() -> str:
    lines = (ROOT / ".github/workflows/ci.yaml").read_text(encoding="utf-8").splitlines()
    start = lines.index("  coverage:")
    end = next(
        index
        for index in range(start + 1, len(lines))
        if re.fullmatch(r"  [a-z][a-z-]*:", lines[index])
    )
    return "\n".join(lines[start:end])


def prerequisite_script(job: str) -> str:
    lines = job.splitlines()
    step = next(
        index
        for index, line in enumerate(lines)
        if line.strip() == "- name: Require successful prerequisite jobs"
    )
    run = next(
        index for index in range(step, len(lines)) if lines[index].strip() == "run: |"
    )
    script = []
    for line in lines[run + 1 :]:
        if line.strip() and not line.startswith("          "):
            break
        script.append(line[10:])
    return "\n".join(script) + "\n"


class CoverageJobBoundaryTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.job = coverage_job()

    def test_job_runs_when_a_prerequisite_does_not_succeed(self):
        self.assertIn("needs: [test, integration, dashboard, static-site]", self.job)
        # Job-level condition: runs after failed/skipped prerequisites, but
        # a cancelled run still stops instead of reporting a fresh failure.
        self.assertRegex(self.job, r"(?m)^    if: \$\{\{ !cancelled\(\) \}\}$")

    def test_prerequisite_gate_is_the_first_step_and_reads_every_result(self):
        steps = re.findall(r"(?m)^      - name: (.+)$", self.job)
        self.assertEqual(steps[0], "Require successful prerequisite jobs")
        for name in PREREQUISITES:
            self.assertIn("${{ needs." + name + ".result }}", self.job)

    def test_prerequisite_gate_fails_closed(self):
        script = prerequisite_script(self.job)
        environment = {
            "TEST_RESULT": "success",
            "INTEGRATION_RESULT": "success",
            "DASHBOARD_RESULT": "success",
            "STATIC_SITE_RESULT": "success",
        }
        cases = [("all succeed", {}, 0)]
        for variable in environment:
            for result in ("failure", "skipped", "cancelled"):
                cases.append((f"{variable}={result}", {variable: result}, 1))
        for label, override, expected in cases:
            with self.subTest(label), tempfile.TemporaryDirectory() as name:
                summary = Path(name) / "summary.md"
                result = subprocess.run(
                    ["bash", "-c", script],
                    env={**os.environ, **environment, **override,
                         "GITHUB_STEP_SUMMARY": str(summary)},
                    text=True,
                    capture_output=True,
                    timeout=30,
                )
                self.assertEqual(result.returncode, expected, result.stdout + result.stderr)
                if expected:
                    self.assertIn("Coverage gate not evaluated", summary.read_text())

    def test_publishing_and_enforcement_cannot_mask_a_blocked_gate(self):
        # No artifact upload when prerequisites blocked scoring, and the
        # deferred enforcement still requires both gates to have succeeded.
        self.assertIn(
            "if: ${{ always() && steps.prerequisites.outcome == 'success' }}", self.job
        )
        self.assertIn('test "$ABSOLUTE_OUTCOME" = success', self.job)
        self.assertIn('test "$COMPARISON_OUTCOME" = success', self.job)


if __name__ == "__main__":
    unittest.main()
