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
MODULE = "github.com/hitesh22rana/chronoverse"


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

def integration_shards() -> dict[str, list[str]]:
    """Parse the integration matrix include list from the workflow."""
    lines = (ROOT / ".github/workflows/ci.yaml").read_text(encoding="utf-8").splitlines()
    shards: dict[str, list[str]] = {}
    current = None
    for line in lines:
        match = re.fullmatch(r"          - shard: ([a-z]+)", line)
        if match:
            current = match.group(1)
            shards[current] = []
            continue
        match = re.fullmatch(rf"              ({re.escape(MODULE)}/\S+)", line)
        if match and current is not None:
            shards[current].append(match.group(1))
        elif line.strip() and not line.startswith("              ") and current is not None \
                and line.strip() != "packages: >-" and not line.strip().startswith("images:"):
            current = None
    return shards


class IntegrationShardTests(unittest.TestCase):
    def test_every_integration_package_is_in_exactly_one_shard(self):
        expected = set()
        for path in ROOT.rglob("*_test.go"):
            if {"node_modules", "target", ".git"} & set(path.parts):
                continue
            if re.search(r"^func TestIntegration", path.read_text(encoding="utf-8"), re.MULTILINE):
                expected.add(f"{MODULE}/{path.parent.relative_to(ROOT).as_posix()}")
        shards = integration_shards()
        assigned = [package for packages in shards.values() for package in packages]
        self.assertEqual(len(assigned), len(set(assigned)), "package in two shards")
        self.assertEqual(set(assigned), expected)

    def test_native_shard_runs_cmd_server_alone(self):
        self.assertEqual(integration_shards()["native"], [f"{MODULE}/cmd/server"])

    def test_shard_artifacts_and_coverage_download(self):
        workflow = (ROOT / ".github/workflows/ci.yaml").read_text(encoding="utf-8")
        self.assertIn("name: coverage-integration-${{ matrix.shard }}", workflow)
        self.assertIn("pattern: coverage-integration-*", workflow)
        self.assertIn("if: ${{ matrix.shard == 'native' }}", workflow)
        # The aggregate job keeps the pre-sharding required check name.
        self.assertIn("name: Integration tests (Docker)\n", workflow)
        self.assertIn('test "$INTEGRATION_RESULT" = success', workflow)
        aggregate = workflow.split("integration-complete:", 1)[1].split("\n  dashboard:", 1)[0]
        self.assertIn("needs: [integration]", aggregate)
        self.assertIn("if: ${{ !cancelled() }}", aggregate)
        self.assertIn("INTEGRATION_PACKAGES: ${{ matrix.packages }}", workflow)
        self.assertIn("fail-fast: false", workflow)
        # The score step refuses anything but the four shard profiles.
        self.assertEqual(len(integration_shards()), 4)
        self.assertIn('test "${#integration_args[@]}" -eq 8', workflow)

    def test_superseded_pull_request_runs_are_cancelled(self):
        workflow = (ROOT / ".github/workflows/ci.yaml").read_text(encoding="utf-8")
        self.assertIn("cancel-in-progress: ${{ github.event_name == 'pull_request' && github.run_attempt == 1 }}", workflow)
        # Non-PR runs get a per-run group so main runs never queue or cancel.
        self.assertIn("group: ci-${{ github.event.pull_request.number || github.run_id }}", workflow)


if __name__ == "__main__":
    unittest.main()
