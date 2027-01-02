"""Every non-release CI job reports failures in a structured form.

A job added without the failure reporter, or a reporter step deleted,
fails here instead of silently returning to raw-log-only failures.
Exemptions name the reason: release jobs run only on tags, the coverage
job already publishes a structured report, and integration-complete is
a single test command over shard results.
"""

from pathlib import Path
import unittest

import yaml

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


class WorkflowLoader(yaml.BaseLoader):
    def construct_mapping(self, node, deep=False):
        result = super().construct_mapping(node, deep)
        if len(result) != len(node.value):
            raise ValueError("duplicate workflow key")
        return result


REPRO = {
    "lint": "make lint", "build": "make build/all",
    "proto-generated": "make generate", "test": "make test/short",
    "integration": "make test/integration",
    "dashboard": "cd dashboard && npm run test:coverage",
    "static-site": "cd static && npm run check",
}
LOGS = {"test": "target/unit-tests.log",
        "integration": "target/integration-tests.log"}
WHEN = "${{ failure() || cancelled() }}"
SHARD = "${{ matrix.shard }}"
ROOT_DIR = "${{ github.workspace }}"
JOB_ENV = {
    "integration": {"INTEGRATION_PARALLELISM": "4",
                    "INTEGRATION_PACKAGES": "${{ matrix.packages }}"},
    "dashboard": {"NODE_OPTIONS": "--use-openssl-ca",
                  "SSL_CERT_FILE": "/etc/ssl/certs/ca-certificates.crt"},
    "static-site": {"NODE_OPTIONS": "--use-openssl-ca",
                    "SSL_CERT_FILE": "/etc/ssl/certs/ca-certificates.crt"},
}
PRIMARY = {'integration': 'cpus=$(getconf _NPROCESSORS_ONLN)\n'
                'echo "::notice title=Integration runner capacity::logical CPUs: '
                '$cpus; package parallelism: $INTEGRATION_PARALLELISM"\n'
                'started=$SECONDS\n'
                'mkdir -p target\n'
                'status=0\n'
                'token="chronoverse-$RANDOM-$RANDOM-$RANDOM"\n'
                'echo "::stop-commands::$token"\n'
                'make test/integration '
                'COVERPROFILE=target/coverage-inputs/integration/coverage.out 2>&1 | '
                'tee target/integration-tests.log || {\n'
                '  results=("${PIPESTATUS[@]}")\n'
                '  status=${results[0]}\n'
                '  if [ "$status" -eq 0 ]; then\n'
                '    status=${results[1]}\n'
                '  fi\n'
                '}\n'
                '# Test output may not end with a newline; the restoration\n'
                '# token must start its own line or the runner never\n'
                '# re-enables workflow commands for the reporter.\n'
                'printf \'\\n::%s::\\n\' "$token"\n'
                'if [ "$status" -eq 0 ]; then\n'
                '  echo "Integration tests ($SHARD): $((SECONDS - started))s; package '
                'parallelism: $INTEGRATION_PARALLELISM." >> "$GITHUB_STEP_SUMMARY" || '
                'echo "::warning::Could not write the integration summary"\n'
                '  exit 0\n'
                'fi\n'
                'echo "Integration tests ($SHARD) failed after $((SECONDS - '
                'started))s; package parallelism: $INTEGRATION_PARALLELISM." >> '
                '"$GITHUB_STEP_SUMMARY" || echo "::warning::Could not write the '
                'integration summary"\n'
                'python scripts/ci/failure_report.py --job integration --verbose \\\n'
                '  --shard "$SHARD" --sha "$GITHUB_SHA" \\\n'
                '  --repro "make test/integration" \\\n'
                '  --exit-code "$status" --log target/integration-tests.log \\\n'
                '  --json-output target/failure-integration.json \\\n'
                '  --summary-file "$GITHUB_STEP_SUMMARY" \\\n'
                '  || echo "::warning title=Failure reporter::failure_report.py '
                'failed; the original test result stands"\n'
                'exit "$status"\n',
 'test': 'mkdir -p target\n'
         'status=0\n'
         'token="chronoverse-$RANDOM-$RANDOM-$RANDOM"\n'
         'echo "::stop-commands::$token"\n'
         'make test/short COVERPROFILE=target/coverage-inputs/unit/coverage.out 2>&1 | '
         'tee target/unit-tests.log || {\n'
         '  results=("${PIPESTATUS[@]}")\n'
         '  status=${results[0]}\n'
         '  if [ "$status" -eq 0 ]; then\n'
         '    status=${results[1]}\n'
         '  fi\n'
         '}\n'
         '# Test output may not end with a newline; the restoration\n'
         '# token must start its own line or the runner never\n'
         '# re-enables workflow commands for the reporter.\n'
         'printf \'\\n::%s::\\n\' "$token"\n'
         'if [ "$status" -eq 0 ]; then\n'
         '  exit 0\n'
         'fi\n'
         'python scripts/ci/failure_report.py --job test \\\n'
         '  --sha "$GITHUB_SHA" --repro "make test/short" \\\n'
         '  --exit-code "$status" --log target/unit-tests.log \\\n'
         '  --json-output target/failure-test.json \\\n'
         '  --summary-file "$GITHUB_STEP_SUMMARY" \\\n'
         '  || echo "::warning title=Failure reporter::failure_report.py failed; the '
         'original test result stands"\n'
         'exit "$status"\n'}
STEP_IFS = {
    ("integration", "Summarize integration package runtimes"): "${{ always() }}",
    ("integration", "Upload native command coverage profiles"):
        "${{ matrix.shard == 'native' }}",
    ("static-site", "Run tests with coverage"):
        "${{ steps.coverage-script.outputs.available == 'true' }}",
    ("static-site", "Upload static coverage report"):
        "${{ steps.coverage-script.outputs.available == 'true' }}",
}
JOB_KEYS = {
    "lint": {"permissions", "runs-on", "steps"},
    "build": {"permissions", "runs-on", "steps"},
    "proto-generated": {"name", "permissions", "runs-on", "steps"},
    "test": {"permissions", "runs-on", "steps"},
    "integration": {"env", "name", "permissions", "runs-on", "steps",
                    "strategy", "timeout-minutes"},
    "dashboard": {"defaults", "env", "name", "permissions", "runs-on",
                  "steps"},
    "static-site": {"defaults", "env", "name", "outputs", "permissions",
                    "runs-on", "steps"},
}


def command(name, inline=False):
    parts = [f"python scripts/ci/failure_report.py --job {name}"]
    sha = '--sha "$GITHUB_SHA"'
    repro = f'--repro "{REPRO[name]}"'
    if name == "integration":
        parts[0] += " --verbose"
        parts.extend([f'--shard "$SHARD" {sha}', repro])
    else:
        parts.append(f"{sha} {repro}")
    if name in LOGS:
        status = '--exit-code "$status" ' if inline else ""
        parts.append(f"{status}--log {LOGS[name]}")
    parts.extend([f"--json-output target/failure-{name}.json",
                  '--summary-file "$GITHUB_STEP_SUMMARY"'])
    if name not in LOGS:
        return " ".join(parts)
    if inline:
        parts.append('|| echo "::warning title=Failure reporter::'
                     'failure_report.py failed; the original test result stands"')
        return " \\\n  ".join(parts) + '\nexit "$status"\n'
    return (f"if [ ! -f target/failure-{name}.json ]; then\n  "
            + " \\\n    ".join(parts) + "\nfi\n")


def check_job(name, job):
    steps = job["steps"]
    report, upload = steps[-2:]
    expected = {"name": "Report failure", "if": WHEN, "run": command(name)}
    if name in ("dashboard", "static-site"):
        expected["working-directory"] = ROOT_DIR
    if name == "integration":
        expected["env"] = {"SHARD": SHARD}
    path = f"target/failure-{name}.json"
    if name in LOGS:
        path += "\n" + LOGS[name] + "\n"
    suffix = "-" + SHARD if name == "integration" else ""
    artifact = {"name": f"failure-{name}{suffix}", "path": path,
                "if-no-files-found": "warn", "overwrite": "true",
                "retention-days": "14"}
    if report != expected or upload != {
        "name": "Upload failure report", "if": WHEN, "with": artifact,
        "uses": "actions/upload-artifact@v7.0.2",
    }:
        return False
    defaults = job.get("defaults", {}).get("run", {})
    if defaults and defaults != {"working-directory": {
            "dashboard": "dashboard", "static-site": "static"}.get(name)}:
        return False
    if "if" in job or "continue-on-error" in job or "needs" in job:
        return False
    if job.get("runs-on") != "ubuntu-latest":
        return False
    if job.get("env") != JOB_ENV.get(name):
        return False
    if set(job) != JOB_KEYS[name]:
        return False
    if job.get("permissions") != {"contents": "read"}:
        return False
    checkout = [step for step in steps if step.get("name") == "Check out code"]
    if checkout != [{"name": "Check out code",
                     "uses": "actions/checkout@v7.0.1"}]:
        return False
    allowed_extras = {
        ("proto-generated", "Verify generated protobuf stubs are committed",
         "shell", "bash"),
        ("test", "Run tests", "shell", "bash"),
        ("integration", "Pull container images for integration tests",
         "env", "{'SHARD_IMAGES': '${{ matrix.images }}'}"),
        ("integration", "Run integration tests", "shell", "bash"),
        ("integration", "Run integration tests", "env",
         "{'SHARD': '${{ matrix.shard }}'}"),
        ("integration", "Report failure", "env",
         "{'SHARD': '${{ matrix.shard }}'}"),
        ("dashboard", "Report failure", "working-directory", ROOT_DIR),
        ("static-site", "Report failure", "working-directory", ROOT_DIR),
    }
    for step in steps:
        if "continue-on-error" in step:
            return False
        for key in ("env", "shell", "working-directory"):
            if key in step and (name, step.get("name"), key,
                                str(step[key])) not in allowed_extras:
                return False
        allowed_if = STEP_IFS.get((name, step.get("name")))
        if step.get("name") in ("Report failure", "Upload failure report"):
            allowed_if = WHEN
        if step.get("if") != allowed_if:
            return False
    if name in LOGS:
        title = "Run tests" if name == "test" else "Run integration tests"
        primary, = [s for s in steps if s.get("name") == title]
        if steps.index(primary) < steps.index(checkout[0]):
            return False
        script = primary["run"]
        fields = {"name": title, "shell": "bash", "run": script}
        if name == "integration":
            fields["env"] = {"SHARD": SHARD}
        return primary == fields and script == PRIMARY[name]
    return True


def uncovered(text):
    try:
        workflow = yaml.load(text, Loader=WorkflowLoader)
    except yaml.YAMLError:
        return ["<invalid YAML>"]
    jobs = workflow["jobs"]
    if not jobs or workflow.get("defaults") or workflow.get("env"):
        return ["<jobs or defaults>"]
    missing = []
    for name in jobs.keys() - RELEASE - EXEMPT:
        try:
            if name in REPRO and check_job(name, jobs[name]):
                continue
        except (KeyError, TypeError, ValueError, AttributeError):
            pass
        missing.append(name)
    return sorted(missing)


class WorkflowGuardTests(unittest.TestCase):
    def test_every_non_release_job_reports_failures(self):
        text = (ROOT / ".github/workflows/ci.yaml").read_text(encoding="utf-8")
        self.assertEqual(uncovered(text), [])
        self.assertEqual(uncovered(text + "\n  new: {steps: []}\n"), ["new"])

    def test_restoration_starts_a_new_line(self):
        # Test output that does not end with a newline must not swallow
        # the restoration token into its last line.
        import subprocess
        for name in ("test", "integration"):
            line, = [entry for entry in PRIMARY[name].splitlines()
                     if entry.startswith("printf ")]
            with self.subTest(job=name):
                result = subprocess.run(
                    ["bash", "-c",
                     "token=tok; printf partial; " + line],
                    capture_output=True, text=True, check=True)
                self.assertEqual(result.stdout, "partial\n::tok::\n")

    def test_decoded_steps(self):
        text = (ROOT / ".github/workflows/ci.yaml").read_text(encoding="utf-8")
        for old, new in (
            ("path: |\n            target/failure-test.json",
             "path: >-\n            target/failure-test.json"),
            ("if [ ! -f target/failure-test.json ]; then",
             "exit 0\n          if [ ! -f target/failure-test.json ]; then"),
            ("- name: Report failure", "- name: Report failure\n        shell: python"),
            ("- name: Report failure", "- name: Report failure\n        env: {PATH: ./bin}"),
            ("  lint:\n", "  lint:\n    defaults: {run: {shell: python}}\n"),
            ("SHARD: " + SHARD, "PART: " + SHARD),
            ("- name: Run tests", "- name: Run tests\n        continue-on-error: true"),
            ("\n  build:", "\n      -\n        run: make lint\n  build:"),
            ("if: " + WHEN, "if: success()"),
            ("shell: bash\n        env:\n          SHARD:",
             "shell: sh\n        env:\n          SHARD:"),
            ("- name: Run linters", "- name: Run linters\n        continue-on-error: true"),
            ("- name: Run linters", "- name: Run linters\n        if: ${{ false }}"),
            ("  lint:\n", "  lint:\n    env: {PATH: ./bin}\n"),
            ("  lint:\n    permissions:", "  lint:\n    needs: [build]\n    permissions:"),
            ('echo "::stop-commands::$token"', "true"),
            ("printf '\\n::%s::\\n' \"$token\"", 'echo "::$token::"'),
            (r"printf '\n::%s::\n'", r"printf '::%s::\n'"),
            ("status=0\n          token=", "status=0\n          exit 0\n          token="),
            ("make test/short", "set +o pipefail\n          make test/short"),
            ('if [ "$status" -eq 0 ]', 'if [ "$status" -ne 0 ]'),
            ("- name: Run linters", "- name: Run linters\n        env: {PATH: ./bin}"),
            ("- name: Run linters", "- name: Run linters\n        if: " + WHEN),
            ("  lint:\n", "  lint:\n    container: alpine\n"),
            ("uses: actions/checkout@v7.0.1",
             "uses: actions/checkout@v7.0.1\n        with: {ref: main}"),
        ):
            with self.subTest(new=new):
                mutated = text.replace(old, new, 1)
                self.assertNotEqual(mutated, text)
                self.assertTrue(uncovered(mutated))
        with self.assertRaises(ValueError):
            uncovered(text + "\n  lint: {steps: []}\n")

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
