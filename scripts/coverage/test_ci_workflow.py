"""Contracts for the CI workflow's coverage job boundary.

The CRAP report check is required for merging, and GitHub can treat a
skipped required check as satisfying branch protection. The coverage job
therefore has to run, and fail itself, when a prerequisite job fails or is
skipped, instead of being skipped along with it. These tests pin that
structure and execute the prerequisite gate script the workflow carries.

They also pin the integration shard matrix. The Makefile selects tests with
an unanchored ``-run TestIntegration``, so the shard guard has to cover
every package that selector can reach: a ``Test`` function whose name
contains ``TestIntegration`` anywhere (not only as a prefix), however it is
indented, and subtests whose name contains it. The guard is deliberately
conservative: any string literal containing ``TestIntegration`` counts,
because subtest names reach ``t.Run`` through table entries, variables,
concatenation and formatting that a scanner cannot follow exactly.
Over-including a package costs one shard slot; under-including one drops
its integration tests from CI silently, so the guard errs that way.
Comments are stripped first, so a mention in prose does not count.
"""

import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
PREREQUISITES = ("test", "integration", "dashboard", "static-site")
MODULE = "github.com/hitesh22rana/chronoverse"
EXPECTED_SHARDS = ("native", "workflows", "jobs", "users")


def workflow_text() -> str:
    return (ROOT / ".github/workflows/ci.yaml").read_text(encoding="utf-8")


def coverage_job() -> str:
    lines = workflow_text().splitlines()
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


def _decode_go_string(raw: str) -> str:
    """Decode the escapes that could hide an ASCII name in a Go string.

    Anything unrecognised is left as written; the caller only searches the
    result for a plain substring, so an imperfect decode can only miss an
    exotic spelling, never invent one.
    """
    escapes = {"a": "\a", "b": "\b", "f": "\f", "n": "\n", "r": "\r",
               "t": "\t", "v": "\v", "\\": "\\", '"': '"', "'": "'"}
    out = []
    index = 0
    while index < len(raw):
        char = raw[index]
        if char != "\\" or index + 1 >= len(raw):
            out.append(char)
            index += 1
            continue
        marker = raw[index + 1]
        widths = {"x": 2, "u": 4, "U": 8}
        if marker in widths:
            digits = raw[index + 2 : index + 2 + widths[marker]]
            try:
                out.append(chr(int(digits, 16)))
                index += 2 + widths[marker]
                continue
            except (ValueError, OverflowError):
                pass
        if marker in "01234567":
            digits = raw[index + 1 : index + 4]
            try:
                out.append(chr(int(digits, 8)))
                index += 1 + len(digits)
                continue
            except (ValueError, OverflowError):
                pass
        out.append(escapes.get(marker, marker))
        index += 2
    return "".join(out)


_GO_TOKEN = re.compile(
    r"//[^\n]*"  # line comment
    r"|/\*.*?\*/"  # block comment
    r'|"(?:\\.|[^"\\\n])*"'  # interpreted string
    r"|`[^`]*`"  # raw string
    r"|'(?:\\.|[^'\\\n])*'",  # rune literal
    re.DOTALL,
)


def _go_code_and_strings(source: str) -> tuple[str, list[str]]:
    """Return Go source with comments and literals blanked, plus literals.

    String literals are replaced in the code by a numbered placeholder so
    literal concatenation (``"Test" + "Integration"``) stays visible as a
    chain the caller can join. Rune literals are blanked without being
    collected: one rune cannot contain the selector text, but a quote rune
    must not start a phantom string. One left-to-right token scan keeps a
    comment marker inside a string, and a quote inside a comment, from
    being read as the other.
    """
    code: list[str] = []
    strings: list[str] = []
    cursor = 0
    for token in _GO_TOKEN.finditer(source):
        code.append(source[cursor : token.start()])
        text = token.group(0)
        if text.startswith("/"):
            code.append("".join("\n" if char == "\n" else " " for char in text))
        elif text.startswith("'"):
            code.append("''")
        else:
            inner = text[1:-1]
            strings.append(_decode_go_string(inner) if text[0] == '"' else inner)
            code.append(f'"{len(strings) - 1}"' + "\n" * inner.count("\n"))
        cursor = token.end()
    code.append(source[cursor:])
    return "".join(code), strings


def has_integration_test(source: str) -> bool:
    """Whether a Go test file can hold a test the selector reaches.

    The Makefile runs ``-run TestIntegration`` unanchored, so any ``Test``
    function whose name contains that text runs, including
    ``TestFooTestIntegration`` and a declaration indented with spaces or a
    tab (legal Go, however gofmt feels about it). A method with such a name
    counts too: a suite runner can reach it, and including its package is
    the safe direction. Any string literal containing the text counts as a
    possible subtest name, alone or joined by literal concatenation,
    because table-driven names are indistinguishable from other strings
    without type information. A single-element ``-run`` pattern does not
    in fact select a subtest under a non-matching parent, so this
    over-includes; that is deliberate, since the package then still runs
    in a shard instead of nowhere if the selector ever grows a slash.
    """
    # Fast path: without the plain text, only an escaped or concatenated
    # spelling can still name such a test, and both need the fragments.
    if "TestIntegration" not in source and not (
        "Test" in source
        and ("Integration" in source or "\\" in source)
    ):
        return False
    code, strings = _go_code_and_strings(source)
    if any("TestIntegration" in text for text in strings):
        return True
    for chain in re.finditer(r'"(\d+)"(?:\s*\+\s*"(\d+)")+', code):
        joined = "".join(strings[int(part)] for part in re.findall(r'"(\d+)"', chain.group(0)))
        if "TestIntegration" in joined:
            return True
    for name in re.findall(
        r"(?m)^[ \t]*func[ \t\r\n]+(?:\([^)]*\)[ \t\r\n]*)?"
        r"([^\W\d]\w*)[ \t\r\n]*\(",
        code,
    ):
        if name.startswith("Test") and "TestIntegration" in name:
            return True
    return False


def integration_test_packages(root: Path = ROOT) -> set[str]:
    """Every package under root holding a test the selector can reach."""
    packages = set()
    # Prune during the walk rather than filtering afterwards: descending
    # into node_modules to discard it costs more than the scan itself.
    for directory, subdirectories, files in os.walk(root):
        # Dot and underscore directories are ignored by the go tool too,
        # so no package the selector runs can hide in one.
        subdirectories[:] = [
            name for name in subdirectories
            if name not in {"node_modules", "target", "vendor"}
            and not name.startswith((".", "_"))
        ]
        for name in files:
            if not name.endswith("_test.go"):
                continue
            path = Path(directory) / name
            if has_integration_test(path.read_text(encoding="utf-8", errors="replace")):
                relative = path.parent.relative_to(root).as_posix()
                packages.add(MODULE if relative == "." else f"{MODULE}/{relative}")
    return packages


def integration_matrix(text: str | None = None) -> dict[str, dict[str, list[str]]]:
    """Parse the integration matrix include list from the workflow.

    Strict on shape: a duplicate shard, a shard without an images or
    packages key, or a malformed package entry raises instead of being
    silently dropped, because a dropped entry is a shard that tests less
    than the matrix claims. Empty package and image lists parse fine and
    are rejected by check_shards, so the failure names the shard.
    """
    lines = (workflow_text() if text is None else text).splitlines()
    shards: dict[str, dict[str, list[str]]] = {}
    current: str | None = None
    in_packages = False

    def close() -> None:
        if current is not None:
            for key in ("images", "packages"):
                if key not in shards[current]:
                    raise ValueError(f"shard {current} has no {key} key")

    for line in lines:
        match = re.fullmatch(r"          - shard: ([a-z][a-z0-9-]*)", line)
        if match:
            close()
            current = match.group(1)
            if current in shards:
                raise ValueError(f"duplicate shard {current}")
            shards[current] = {}
            in_packages = False
            continue
        if current is None or not line.strip() or line.lstrip().startswith("#"):
            continue
        indent = len(line) - len(line.lstrip(" "))
        if indent < 12:
            close()
            current = None
            in_packages = False
            continue
        match = re.fullmatch(r"            images:(?: (.*))?", line)
        if match:
            if "images" in shards[current]:
                raise ValueError(f"shard {current} has two images keys")
            shards[current]["images"] = (match.group(1) or "").split()
            in_packages = False
            continue
        if line == "            packages: >-":
            if "packages" in shards[current]:
                raise ValueError(f"shard {current} has two packages keys")
            shards[current]["packages"] = []
            in_packages = True
            continue
        match = re.fullmatch(rf"              ({re.escape(MODULE)}/\S+)", line)
        if match and in_packages:
            shards[current]["packages"].append(match.group(1))
            continue
        raise ValueError(f"unrecognised line in shard {current}: {line!r}")
    close()
    return shards


def integration_shards(text: str | None = None) -> dict[str, list[str]]:
    return {shard: entry["packages"] for shard, entry in integration_matrix(text).items()}


def check_shards(matrix: dict[str, dict[str, list[str]]]) -> None:
    """Reject a matrix that would run a shard with nothing to do.

    An empty packages list is the dangerous case: the Makefile treats an
    empty INTEGRATION_PACKAGES as every discovered package, so an emptied
    shard would silently rerun the whole suite in parallel with the other
    shards instead of failing. An empty images list would still pass,
    because Testcontainers pulls what it needs; it just loses the
    pre-pull the matrix exists to pin.
    """
    if tuple(matrix) != EXPECTED_SHARDS:
        raise ValueError(
            f"shards are {sorted(matrix)}, want exactly {list(EXPECTED_SHARDS)}"
        )
    assigned: list[str] = []
    for shard in EXPECTED_SHARDS:
        packages = matrix[shard]["packages"]
        images = matrix[shard]["images"]
        if not packages:
            raise ValueError(f"shard {shard} has no packages")
        if not images:
            raise ValueError(f"shard {shard} has no images")
        if len(images) != len(set(images)):
            raise ValueError(f"shard {shard} lists an image twice")
        for image in images:
            if ":" not in image.rsplit("/", 1)[-1]:
                raise ValueError(f"shard {shard} image {image} has no tag")
        assigned.extend(packages)
    if len(assigned) != len(set(assigned)):
        raise ValueError("a package is in two shards")


def upload_artifact_blocks(text: str) -> list[tuple[str, str]]:
    """The (name, step text) of every upload-artifact step in the workflow."""
    blocks = []
    lines = text.splitlines()
    for index, line in enumerate(lines):
        if "uses: actions/upload-artifact@" not in line:
            continue
        block = []
        for following in lines[index + 1 :]:
            if re.match(r"      - name: ", following) or re.fullmatch(
                r"  [a-z][a-z-]*:", following
            ):
                break
            block.append(following)
        name = next(
            (entry.strip()[len("name: "):] for entry in block
             if entry.strip().startswith("name: ")),
            "",
        )
        blocks.append((name, "\n".join(block)))
    return blocks


def check_uploads_overwrite(text: str) -> None:
    """Every upload must replace its artifact on a rerun.

    Artifacts are immutable within a run attempt, so re-running a failed
    job re-uploads the same name and fails at the upload step, after the
    tests passed, unless the step opts into overwriting the previous
    attempt's artifact.
    """
    blocks = upload_artifact_blocks(text)
    if not blocks:
        raise ValueError("no upload-artifact steps found")
    for name, block in blocks:
        if not re.search(r"(?m)^          overwrite: true$", block):
            raise ValueError(f"upload {name or '(unnamed)'} has no overwrite: true")


def check_rerun_isolated(text: str) -> None:
    """A rerun gets its own concurrency groups, at workflow and job level.

    Attempt 1 of a pull request run shares a group with the next push, so
    the newer run cancels or replaces the superseded one. A rerun
    (attempt 2 or later) in that same group would be replaced while
    pending by a new push, or cancel the newer run, depending on order;
    isolating it by run id and attempt keeps both alive. The coverage
    job's group needs the same treatment or a rerun's report job is the
    one that disappears.
    """
    groups = re.findall(r"(?m)^\s+group: (.+)$", text)
    if len(groups) != 2:
        raise ValueError(f"expected 2 concurrency groups, found {groups}")
    for group in groups:
        if "github.run_attempt > 1" not in group or "github.run_id" not in group:
            raise ValueError(f"concurrency group is not rerun-isolated: {group}")
    cancels = re.findall(r"(?m)^\s+cancel-in-progress: (.+)$", text)
    expected = "${{ github.event_name == 'pull_request' && github.run_attempt == 1 }}"
    if cancels != [expected, expected]:
        raise ValueError(f"cancel-in-progress expressions changed: {cancels}")


def profile_validator_script(text: str | None = None) -> str:
    """The score step's integration profile validator, as the workflow runs it."""
    lines = (workflow_text() if text is None else text).splitlines()
    marker = next(
        index for index, line in enumerate(lines)
        if "validate-integration-profiles" in line
    )
    start = next(
        index for index in range(marker, -1, -1) if "<<'PYTHON'" in lines[index]
    )
    end = next(
        index for index in range(marker, len(lines)) if lines[index].strip() == "PYTHON"
    )
    return "\n".join(line[10:] for line in lines[start + 1 : end]) + "\n"


class IntegrationShardTests(unittest.TestCase):
    def test_every_integration_package_is_in_exactly_one_shard(self):
        matrix = integration_matrix()
        check_shards(matrix)
        assigned = [package for entry in matrix.values() for package in entry["packages"]]
        self.assertEqual(set(assigned), integration_test_packages())

    def test_native_shard_runs_cmd_server_alone(self):
        self.assertEqual(integration_shards()["native"], [f"{MODULE}/cmd/server"])

    def test_guard_matches_the_unanchored_selector(self):
        positives = {
            "plain": "func TestIntegrationFoo(t *testing.T) {}",
            "indented spaces": "  func TestIntegrationFoo(t *testing.T) {}",
            "indented tab": "\tfunc TestIntegrationFoo(t *testing.T) {}",
            "substring name": "func TestFooTestIntegrationBar(t *testing.T) {}",
            "unicode suffix": "func TestIntegration\u6771\u4eac(t *testing.T) {}",
            "name on next line": "func\nTestIntegrationFoo(t *testing.T) {}",
            "suite method": "func (s *Suite) TestIntegrationFoo() {}",
            "subtest": 'func TestFoo(t *testing.T) { t.Run("TestIntegrationSub", nil) }',
            "raw subtest": "func TestFoo(t *testing.T) { t.Run(`TestIntegrationSub`, nil) }",
            "table name": 'var cases = []struct{ name string }{{name: "TestIntegrationSub"}}',
            "concatenated name": 'func TestFoo(t *testing.T) { t.Run("Test" + "IntegrationSub", nil) }',
            "escaped name": r'func TestFoo(t *testing.T) { t.Run("Test\x49ntegrationSub", nil) }',
            "string before code": 'var u = "https://example.test//x"\nfunc TestIntegrationFoo(t *testing.T) {}',
            "quote rune before code": "var q = '\"'\nfunc TestIntegrationFoo(t *testing.T) {}",
        }
        for label, source in positives.items():
            with self.subTest(label):
                self.assertTrue(has_integration_test(source), source)
        negatives = {
            "unit only": "func TestFoo(t *testing.T) { t.Run(\"plain\", nil) }",
            "line comment": "// func TestIntegrationFoo(t *testing.T) {}\nfunc TestFoo(t *testing.T) {}",
            "block comment": "/* t.Run(\"TestIntegrationSub\", nil) */\nfunc TestFoo(t *testing.T) {}",
            "benchmark": "func BenchmarkTestIntegrationFoo(b *testing.B) {}",
            "lowercase": "func TestintegrationFoo(t *testing.T) {}",
            "helper": "func integrationTestFoo(t *testing.T) {}",
        }
        for label, source in negatives.items():
            with self.subTest(label):
                self.assertFalse(has_integration_test(source), source)

    def test_shard_matrix_rejects_empty_and_duplicate_entries(self):
        matrix = integration_matrix()
        mutations = {}
        empty_packages = {shard: dict(entry) for shard, entry in matrix.items()}
        empty_packages["jobs"] = {"packages": [], "images": matrix["jobs"]["images"]}
        mutations["empty packages"] = empty_packages
        empty_images = {shard: dict(entry) for shard, entry in matrix.items()}
        empty_images["users"] = {"packages": matrix["users"]["packages"], "images": []}
        mutations["empty images"] = empty_images
        duplicate = {shard: dict(entry) for shard, entry in matrix.items()}
        duplicate["jobs"] = {
            "packages": matrix["jobs"]["packages"] + matrix["native"]["packages"],
            "images": matrix["jobs"]["images"],
        }
        mutations["package in two shards"] = duplicate
        mutations["missing shard"] = {
            shard: entry for shard, entry in matrix.items() if shard != "users"
        }
        mutations["extra shard"] = {
            **matrix, "extra": {"packages": [f"{MODULE}/cmd/server"], "images": ["alpine:3"]}
        }
        untagged = {shard: dict(entry) for shard, entry in matrix.items()}
        untagged["native"] = {"packages": matrix["native"]["packages"], "images": ["postgres"]}
        mutations["untagged image"] = untagged
        for label, mutated in mutations.items():
            with self.subTest(label):
                with self.assertRaises(ValueError):
                    check_shards(mutated)

    def test_shard_parser_rejects_malformed_matrix(self):
        shard = (
            "          - shard: {name}\n"
            "            images: postgres:1\n"
            "            packages: >-\n"
            f"              {MODULE}/cmd/server\n"
        )
        with self.assertRaises(ValueError):
            integration_matrix(shard.format(name="native") + shard.format(name="native"))
        with self.assertRaises(ValueError):
            integration_matrix(
                "          - shard: native\n"
                "            packages: >-\n"
                f"              {MODULE}/cmd/server\n"
            )
        with self.assertRaises(ValueError):
            integration_matrix(
                "          - shard: native\n"
                "            images: postgres:1\n"
                "            packages: >-\n"
                "              not-a-package\n"
            )

    def test_shard_artifacts_and_coverage_download(self):
        workflow = workflow_text()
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
        self.assertIn("SHARD_IMAGES: ${{ matrix.images }}", workflow)
        self.assertIn('docker pull "$image"', workflow)
        self.assertIn("fail-fast: false", workflow)
        # The score step validates the four named shard profiles instead of
        # globbing whatever downloaded.
        self.assertEqual(len(integration_shards()), 4)
        self.assertIn('test "${#integration_args[@]}" -eq 8', workflow)
        self.assertNotIn("integration/*/coverage.out", workflow)

    def test_superseded_pull_request_runs_are_cancelled(self):
        workflow = workflow_text()
        check_rerun_isolated(workflow)
        # Attempt 1 keeps the shared per-PR group so a new push supersedes
        # it; non-PR runs fall back to a per-run group.
        self.assertIn("github.event.pull_request.number || github.run_id", workflow)
        self.assertIn("github.event.pull_request.number || github.sha", workflow)
        # Pin the exact threshold the isolation depends on, not only the
        # helper's substring check: attempt 2 is the first rerun.
        self.assertEqual(workflow.count("github.run_attempt > 1"), 2)
        with self.assertRaises(ValueError):
            check_rerun_isolated(
                workflow.replace(
                    "group: ci-${{ github.run_attempt > 1 && "
                    "format('rerun-{0}-{1}', github.run_id, github.run_attempt) || "
                    "github.event.pull_request.number || github.run_id }}",
                    "group: ci-${{ github.event.pull_request.number || github.run_id }}",
                )
            )

    def test_every_upload_overwrites_on_rerun(self):
        workflow = workflow_text()
        check_uploads_overwrite(workflow)
        names = {name for name, _ in upload_artifact_blocks(workflow)}
        self.assertEqual(
            names,
            {
                "coverage-unit",
                "coverage-command-native",
                "coverage-integration-${{ matrix.shard }}",
                "coverage-dashboard",
                "coverage-wasm",
                "coverage-static",
                "crap-report",
                "failure-lint",
                "failure-build",
                "failure-proto-generated",
                "failure-test",
                "failure-integration-${{ matrix.shard }}",
                "failure-dashboard",
                "failure-static-site",
            },
        )
        with self.assertRaises(ValueError):
            check_uploads_overwrite(workflow.replace("overwrite: true\n", "", 1))


def setup_action_text() -> str:
    path = ROOT / ".github/actions/setup-go-env/action.yaml"
    return path.read_text(encoding="utf-8")


def install_tools_script(step_name="Install requested tools") -> str:
    """One setup action step's script, as the workflow runs it."""
    lines = setup_action_text().splitlines()
    step = next(
        index
        for index, line in enumerate(lines)
        if line.strip() == f"- name: {step_name}"
    )
    run = next(
        index for index in range(step, len(lines)) if lines[index].strip() == "run: |"
    )
    script = []
    for line in lines[run + 1 :]:
        if line.strip() and not line.startswith("        "):
            break
        script.append(line[8:])
    return "\n".join(script) + "\n"


class SetupGoEnvTests(unittest.TestCase):
    """Setup installs only the tools a job runs, when binaries are missing.

    Every Go job target already regenerates stubs through ``dependencies``,
    so setup running it too paid generate plus tidy twice per job; the
    proto job, whose check is regeneration itself, now runs ``make
    generate`` explicitly. golangci-lint is lint-only and mockgen runs in
    no CI job, so neither belongs in every job's setup.
    """

    VERSION_OUTPUT = {
        "buf": "1.76.0",
        "protoc-gen-go": "protoc-gen-go v1.36.12",
        "protoc-gen-go-grpc": "protoc-gen-go-grpc 1.6.2",
        "golangci-lint": "golangci-lint has version 2.16.0 built with go1.27.5",
        "mockgen": "v0.6.0",
    }

    def run_install(
        self,
        tools,
        present=(),
        produce=True,
        present_dirs=(),
        buf_output="1.76.0",
        buf_exit=0,
        present_noexec=(),
        extra_files=(),
        extra_bin_files=(),
        extra_bin_symlinks=(),
        extra_bin_dirs=(),
        present_symlinks=(),
        broken_symlinks=(),
        bin_mode=None,
        extra_bin_dir_mode=None,
        present_dir_mode=None,
        fail_find=False,
        produce_symlink=(),
        produce_extra=(),
        bin_symlink=False,
        version_output=None,
        produce_wrong=(),
        produce_wrong_once=(),
        buf_version_env="v1.76.0",
    ):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name)
        self.last_root = root
        bindir = root / ".bin"
        if bin_symlink:
            outside = root / "outside"
            outside.mkdir()
            bindir.symlink_to(outside, target_is_directory=True)
            bindir = outside
        else:
            bindir.mkdir()
        outputs = dict(self.VERSION_OUTPUT)
        outputs["buf"] = buf_output
        if version_output:
            outputs.update(version_output)
        for binary in present:
            path = bindir / binary
            exit_line = f"exit {buf_exit}\n" if binary == "buf" and buf_exit else ""
            path.write_text(
                f"#!/bin/sh\necho '{outputs[binary]}'\n{exit_line}",
                encoding="utf-8",
            )
            path.chmod(0o644 if binary in present_noexec else 0o755)
        for binary in present_dirs:
            squat = bindir / binary
            squat.mkdir()
            (squat / "inner").write_text("", encoding="utf-8")
            if present_dir_mode is not None:
                squat.chmod(present_dir_mode)
        for name in extra_files:
            (root / name).write_text("", encoding="utf-8")
        for name in extra_bin_files:
            path = bindir / name
            path.write_text("#!/bin/sh\necho shadowed\n", encoding="utf-8")
            path.chmod(0o755)
        outside = root / "outside"
        outside.mkdir(exist_ok=True)
        for name in extra_bin_symlinks:
            target = outside / name
            target.write_text("#!/bin/sh\necho shadowed\n", encoding="utf-8")
            target.chmod(0o755)
            (bindir / name).symlink_to(target)
        for name in extra_bin_dirs:
            nested = bindir / name
            nested.mkdir()
            (nested / "go").write_text("#!/bin/sh\necho shadowed\n", encoding="utf-8")
            if extra_bin_dir_mode is not None:
                nested.chmod(extra_bin_dir_mode)
        for binary in present_symlinks:
            target = outside / binary
            target.write_text(
                f"#!/bin/sh\necho '{outputs[binary]}'\n", encoding="utf-8"
            )
            target.chmod(0o755)
            (bindir / binary).symlink_to(target)
        for binary in broken_symlinks:
            (bindir / binary).symlink_to(outside / "nonexistent" / binary)
        if bin_mode is not None:
            bindir.chmod(bin_mode)
        fakebin = root / "fakebin"
        fakebin.mkdir()
        if fail_find:
            fake_find = fakebin / "find"
            fake_find.write_text(
                "#!/bin/sh\necho 'find: permission denied' >&2\nexit 1\n",
                encoding="utf-8",
            )
            fake_find.chmod(0o755)
        log = root / "make.log"
        fake_make = fakebin / "make"
        fake_make.write_text(
            "#!/bin/sh\n"
            f"ls -A .bin 2>/dev/null | sort | tr '\\n' ' ' >> \"{root}/bin-at-make.log\"\n"
            f"echo >> \"{root}/bin-at-make.log\"\n"
            "case \"$2\" in\n"
            f"  tools/versions/*) echo \"$2\" >> \"{root}/versions.log\" ;;\n"
            "esac\n"
            "case \"$2\" in\n"
            "  tools/versions/generate) printf '%s\\n' 'buf v1.76.0' "
            "'protoc-gen-go v1.36.12' 'protoc-gen-go-grpc v1.6.2'; exit 0 ;;\n"
            "  tools/versions/lint) echo 'golangci-lint v2.16.0'; exit 0 ;;\n"
            "  tools/versions/mockgen) echo 'mockgen v0.6.0'; exit 0 ;;\n"
            "esac\n"
            f'echo "$* buf=$BUF_VERSION go_bin=${{GO_BIN:-unset}} '
            "protoc=${PROTOC_GEN_GO_VERSION:-unset} "
            "grpc=${PROTOC_GEN_GO_GRPC_VERSION:-unset} "
            "mockgen=${MOCKGEN_VERSION:-unset} "
            "golangci=${GOLANGCI_LINT_VERSION:-unset} "
            "goos=${GOOS:-unset} goarch=${GOARCH:-unset} "
            "cgo=${CGO_ENABLED:-unset} goflags=${GOFLAGS:-unset} "
            "gopath=${GOPATH:-unset} goproxy=${GOPROXY:-unset} "
            "gosumdb=${GOSUMDB:-unset} gonosumdb=${GONOSUMDB:-unset} "
            "goprivate=${GOPRIVATE:-unset} goenv=${GOENV:-unset} "
            "makeflags=${MAKEFLAGS:-unset} "
            "makeoverrides=${MAKEOVERRIDES:-unset} "
            "makefiles=${MAKEFILES:-unset} "
            "go111=${GO111MODULE:-unset} gowork=${GOWORK:-unset} "
            "goamd64=${GOAMD64:-unset} goexp=${GOEXPERIMENT:-unset} "
            "gonoproxy=${GONOPROXY:-unset} goinsecure=${GOINSECURE:-unset} "
            "govcs=${GOVCS:-unset} "
            f'gotc=${{GOTOOLCHAIN:-unset}}" >> "{log}"\n'
            "case \"$1\" in\n"
            "  tools/generate) binaries='buf protoc-gen-go protoc-gen-go-grpc' ;;\n"
            "  tools/lint) binaries='golangci-lint' ;;\n"
            "  tools/mockgen) binaries='mockgen' ;;\n"
            "esac\n"
            + (
                "for binary in $binaries; do\n"
                "  case $binary in\n"
                "    buf) out='1.76.0' ;;\n"
                "    protoc-gen-go) out='protoc-gen-go v1.36.12' ;;\n"
                "    protoc-gen-go-grpc) out='protoc-gen-go-grpc 1.6.2' ;;\n"
                "    golangci-lint) out='golangci-lint has version 2.16.0' ;;\n"
                "    mockgen) out='v0.6.0' ;;\n"
                "  esac\n"
                "  case \" $PRODUCE_WRONG \" in *\" $binary \"*) out='wrong 0.0.1' ;; esac\n"
                "  case \" $PRODUCE_WRONG_ONCE \" in *\" $binary \"*) "
                "[ -e .wrong-once-$binary ] || { out='wrong 0.0.1'; touch .wrong-once-$binary; } ;; esac\n"
                "  printf '#!/bin/sh\\necho \"%s\"\\n' \"$out\" > \".bin/$binary\"\n"
                "  chmod +x \".bin/$binary\"\n"
                "done\n"
                "for binary in $PRODUCE_EXTRA; do\n"
                "  printf '#!/bin/sh\\necho shadowed\\n' > \".bin/$binary\"\n"
                "  chmod +x \".bin/$binary\"\n"
                "done\n"
                "for binary in $PRODUCE_SYMLINK; do\n"
                "  case $binary in\n"
                "    buf) out='1.76.0' ;; * ) out='wrong 0.0.1' ;;\n"
                "  esac\n"
                "  printf '#!/bin/sh\\necho \"%s\"\\n' \"$out\" > \"outside-$binary\"\n"
                "  chmod +x \"outside-$binary\"\n"
                "  ln -sf \"$(pwd)/outside-$binary\" \".bin/$binary\"\n"
                "done\n"
                if produce
                else ""
            ),
            encoding="utf-8",
        )
        fake_make.chmod(0o755)
        env = {
            **os.environ,
            "PATH": f"{fakebin}:{os.environ['PATH']}",
            "TOOLS_INPUT": tools,
            "BUF_VERSION": buf_version_env,
            "PRODUCE_WRONG": " ".join(produce_wrong),
            "GO_VERSION": "1.27.5",
            "PRODUCE_WRONG_ONCE": " ".join(produce_wrong_once),
            "PRODUCE_EXTRA": " ".join(produce_extra),
            "PRODUCE_SYMLINK": " ".join(produce_symlink),
            "GO_BIN": "/tmp/nowhere",
            "PROTOC_GEN_GO_VERSION": "v9.9.9",
            "PROTOC_GEN_GO_GRPC_VERSION": "v9.9.9",
            "MOCKGEN_VERSION": "v9.9.9",
            "GOLANGCI_LINT_VERSION": "v9.9.9",
            "GOOS": "windows",
            "GOARCH": "386",
            "CGO_ENABLED": "1",
            "GOFLAGS": "-tags=hostile",
            "GOPATH": "/tmp/nowhere",
            "GOPROXY": "off",
            "GOSUMDB": "off",
            "GONOSUMDB": "off",
            "GOPRIVATE": "example.com",
            "GOENV": "/tmp/nowhere/goenv",
            "MAKEFLAGS": "GOLANGCI_LINT_VERSION=v9.9.9",
            "MAKEOVERRIDES": "GOLANGCI_LINT_VERSION=v9.9.9",
            "MAKEFILES": "/tmp/nowhere/hostile.mk",
            "GO111MODULE": "off",
            "GOWORK": "/nonexistent/go.work",
            "GOAMD64": "v3",
            "GOEXPERIMENT": "hostile",
            "GONOPROXY": "off",
            "GOINSECURE": "example.com",
            "GOVCS": "off",
            "IFS": ":",
            "GOTOOLCHAIN": "go1.0.0",
            "GITHUB_PATH": str(root / "github_path"),
            "GITHUB_ENV": str(root / "github_env"),
        }
        result = subprocess.run(
            ["bash", "-c", "IFS=:;\n" + install_tools_script()],
            cwd=root,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        calls = log.read_text(encoding="utf-8").splitlines() if log.exists() else []
        github_path = root / "github_path"
        path_entries = (
            github_path.read_text(encoding="utf-8").splitlines()
            if github_path.exists()
            else []
        )
        github_env = root / "github_env"
        env_entries = (
            github_env.read_text(encoding="utf-8").splitlines()
            if github_env.exists()
            else []
        )
        versions_log = root / "versions.log"
        version_calls = (
            versions_log.read_text(encoding="utf-8").splitlines()
            if versions_log.exists()
            else []
        )
        return result, calls, path_entries, env_entries, version_calls

    def test_installs_only_requested_subsets(self):
        result, calls, path_entries, env_entries, version_calls = self.run_install("generate")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, ["tools/generate buf=v1.76.0 go_bin=unset protoc=unset grpc=unset mockgen=unset golangci=unset goos=unset goarch=unset cgo=0 goflags=unset gopath=unset goproxy=unset gosumdb=unset gonosumdb=unset goprivate=unset goenv=off makeflags=unset makeoverrides=unset makefiles=unset go111=on gowork=off goamd64=unset goexp=unset gonoproxy=unset goinsecure=unset govcs=unset gotc=local"])
        self.assertIn("buf version: 1.76.0", result.stdout)
        self.assertEqual(len(env_entries), 2)
        self.assertTrue(env_entries[0].startswith("GO_BIN="))
        self.assertTrue(env_entries[0].endswith("/.bin"))
        self.assertEqual(env_entries[1], "BUF_VERSION=v1.76.0")
        self.assertEqual(len(path_entries), 1)
        self.assertTrue(path_entries[0].endswith("/.bin"))
        result, calls, path_entries, env_entries, version_calls = self.run_install("generate-lint")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, ["tools/generate buf=v1.76.0 go_bin=unset protoc=unset grpc=unset mockgen=unset golangci=unset goos=unset goarch=unset cgo=0 goflags=unset gopath=unset goproxy=unset gosumdb=unset gonosumdb=unset goprivate=unset goenv=off makeflags=unset makeoverrides=unset makefiles=unset go111=on gowork=off goamd64=unset goexp=unset gonoproxy=unset goinsecure=unset govcs=unset gotc=local", "tools/lint buf=v1.76.0 go_bin=unset protoc=unset grpc=unset mockgen=unset golangci=unset goos=unset goarch=unset cgo=0 goflags=unset gopath=unset goproxy=unset gosumdb=unset gonosumdb=unset goprivate=unset goenv=off makeflags=unset makeoverrides=unset makefiles=unset go111=on gowork=off goamd64=unset goexp=unset gonoproxy=unset goinsecure=unset govcs=unset gotc=local"])
        self.assertEqual(version_calls, ["tools/versions/generate", "tools/versions/lint"])
        result, calls, path_entries, env_entries, version_calls = self.run_install("mockgen")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, ["tools/mockgen buf=v1.76.0 go_bin=unset protoc=unset grpc=unset mockgen=unset golangci=unset goos=unset goarch=unset cgo=0 goflags=unset gopath=unset goproxy=unset gosumdb=unset gonosumdb=unset goprivate=unset goenv=off makeflags=unset makeoverrides=unset makefiles=unset go111=on gowork=off goamd64=unset goexp=unset gonoproxy=unset goinsecure=unset govcs=unset gotc=local"])

    def test_restored_binaries_skip_install(self):
        present = ("buf", "protoc-gen-go", "protoc-gen-go-grpc", "golangci-lint")
        result, calls, path_entries, env_entries, version_calls = self.run_install("generate-lint", present=present)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [])
        # A partial restore installs the whole subset again rather than
        # trusting the binaries that happen to be present, whichever
        # binary is the missing one.
        for missing in present[:3]:
            with self.subTest(missing=missing):
                partial = tuple(b for b in present[:3] if b != missing)
                result, calls, path_entries, env_entries, version_calls = self.run_install(
                    "generate", present=partial
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(calls, ["tools/generate buf=v1.76.0 go_bin=unset protoc=unset grpc=unset mockgen=unset golangci=unset goos=unset goarch=unset cgo=0 goflags=unset gopath=unset goproxy=unset gosumdb=unset gonosumdb=unset goprivate=unset goenv=off makeflags=unset makeoverrides=unset makefiles=unset go111=on gowork=off goamd64=unset goexp=unset gonoproxy=unset goinsecure=unset govcs=unset gotc=local"])
        # A present but non-executable file is not a restored tool.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=present[:3],
            present_noexec=("protoc-gen-go",),
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 1)
        # A directory squatting on a binary name is not a restored tool.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=("protoc-gen-go", "protoc-gen-go-grpc"),
            present_dirs=("buf",),
        )
        self.assertEqual(len(calls), 1)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_unrequested_bin_entries_are_pruned_before_publishing(self):
        present = ("buf", "protoc-gen-go", "protoc-gen-go-grpc")
        # An extra executable restored with .bin would shadow the real
        # tool once .bin is published on PATH, even though every
        # requested binary checks out. Hidden entries count too.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=present,
            # Unrequested subset binaries, space-spanning names that
            # substring matching would keep, a symlink and a directory
            # extra: every shape must prune, not only regular files.
            extra_bin_files=(
                "go",
                "make",
                ".hidden",
                "golangci-lint",
                "mockgen",
                "buf protoc-gen-go",
                " buf",
            ),
            extra_bin_symlinks=("tar",),
            extra_bin_dirs=("nested",),
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [])
        self.assertEqual(
            sorted(p.name for p in (self.last_root / ".bin").iterdir()),
            sorted(present),
        )
        self.assertEqual(len(path_entries), 1)
        # Extras must already be gone when make first runs, not only
        # by publish time: the Makefile puts GO_BIN first on PATH, so
        # a restored .bin/go would execute during install itself.
        at_make = (self.last_root / "bin-at-make.log").read_text(
            encoding="utf-8"
        ).splitlines()
        self.assertTrue(at_make)
        for line in at_make:
            self.assertEqual(line, "buf protoc-gen-go protoc-gen-go-grpc ")
        # A find failure must be fatal, never a silent no-op prune:
        # the list goes through a file under set -e, and a restored
        # execute-only .bin is made listable first. Pinned textually
        # because the harness may run as root, where modes do not bite.
        action = setup_action_text()
        self.assertIn("chmod u+rwx ./.bin", action)
        self.assertIn(
            'find ./.bin -mindepth 1 -maxdepth 1 -print0 > "$list"', action
        )
        self.assertNotIn("< <(find", action)
        # Execute-only restored .bin still prunes and publishes.
        try:
            result, calls, path_entries, env_entries, version_calls = (
                self.run_install(
                    "generate",
                    present=present,
                    extra_bin_files=("go",),
                    bin_mode=0o111,
                )
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                sorted(p.name for p in (self.last_root / ".bin").iterdir()),
                sorted(present),
            )
        finally:
            (self.last_root / ".bin").chmod(0o755)
        # A requested name restored as a symlink, working or dangling,
        # is replaced by a real installed file; the link target and
        # its content are never what gets verified or cached.
        for kwargs in (
            {"present_symlinks": ("buf",)},
            {"broken_symlinks": ("buf",)},
        ):
            with self.subTest(**kwargs):
                result, calls, path_entries, env_entries, version_calls = (
                    self.run_install(
                        "generate",
                        present=("protoc-gen-go", "protoc-gen-go-grpc"),
                        **kwargs,
                    )
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(len(calls), 1)
                self.assertFalse((self.last_root / ".bin" / "buf").is_symlink())
                self.assertEqual(
                    sorted(p.name for p in (self.last_root / ".bin").iterdir()),
                    sorted(present),
                )
        # An extra produced during install is pruned before publishing
        # and caching as well.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate", produce_extra=("go",)
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(
            sorted(p.name for p in (self.last_root / ".bin").iterdir()),
            sorted(present),
        )
        # Restrictive modes below the top level self-heal too: a
        # read-only extra tree prunes and a read-only squatting tree
        # clears, instead of failing every run on an immutable cache
        # entry. Pinned textually as well, since root ignores modes.
        self.assertIn("chmod -R u+rwx", action)
        self.assertGreaterEqual(action.count('rm -f "$list"'), 3)
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=present,
            extra_bin_dirs=("nested",),
            extra_bin_dir_mode=0o555,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(
            sorted(p.name for p in (self.last_root / ".bin").iterdir()),
            sorted(present),
        )
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=("protoc-gen-go", "protoc-gen-go-grpc"),
            present_dirs=("buf",),
            present_dir_mode=0o555,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 1)
        # A find failure is fatal with nothing published, never a
        # silent no-op prune that lets extras shadow later steps.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=present,
            extra_bin_files=("go",),
            fail_find=True,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(path_entries, [])
        self.assertEqual(env_entries, [])
        # A requested symlink produced by install fails closed before
        # publishing: only real verified files enter the cache.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate", produce_symlink=("buf",)
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not a regular file", result.stderr)
        self.assertEqual(path_entries, [])
        self.assertEqual(env_entries, [])
        # An extra produced by a reinstall, not only the first
        # install, is pruned: the second prune runs after the
        # version-check loop, not before it.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=present,
            version_output={"buf": "0.0.1"},
            produce_extra=("go",),
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 1)
        self.assertEqual(
            sorted(p.name for p in (self.last_root / ".bin").iterdir()),
            sorted(present),
        )
        # A symlinked .bin is replaced, never pruned through: files at
        # the link target survive and the published directory is real.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=present,
            extra_bin_files=("go",),
            bin_symlink=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.last_root / "outside" / "go").exists())
        self.assertFalse((self.last_root / ".bin").is_symlink())
        self.assertEqual(
            sorted(p.name for p in (self.last_root / ".bin").iterdir()),
            sorted(present),
        )

    def test_wrong_version_restored_binary_reinstalls_and_self_heals(self):
        present = ("buf", "protoc-gen-go", "protoc-gen-go-grpc", "golangci-lint")
        # A bad exact-key cache entry cannot be overwritten, so setup
        # reinstalls the subset and rechecks instead of failing forever.
        for binary, output in (
            ("buf", "0.0.1"),
            ("protoc-gen-go", "protoc-gen-go v0.0.1"),
            ("protoc-gen-go-grpc", "protoc-gen-go-grpc 0.0.1"),
            ("golangci-lint", "golangci-lint has version 0.0.1"),
            ("golangci-lint", "golangci-lint has version 2.16.0-rc1"),
            ("golangci-lint", "golangci-lint has version 0.0.1 built with go2.16.0"),
            ("golangci-lint", "golangci-lint has version 2.16.0 built with go1.20.0"),
            ("buf", "buf 1.76.0"),
            ("protoc-gen-go", "protoc-gen-go v1.36.12-rc1"),
        ):
            with self.subTest(binary=binary, output=output):
                result, calls, path_entries, env_entries, version_calls = self.run_install(
                    "generate-lint",
                    present=present,
                    version_output={binary: output},
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"{binary} version mismatch", result.stderr)
                self.assertEqual(len(calls), 1)
        # Correct version printed, then failure: capture must not mask
        # it, and the reinstall self-heals the same way.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate", present=present[:3], buf_exit=9
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("buf --version failed", result.stderr)
        self.assertEqual(len(calls), 1)

    def test_wrong_mockgen_reinstalls_and_clobber_is_rechecked(self):
        present = ("buf", "protoc-gen-go", "protoc-gen-go-grpc", "mockgen")
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate-mockgen",
            present=present,
            version_output={"mockgen": "v0.0.1"},
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 1)
        self.assertIn("tools/mockgen", calls[0])
        # Reinstalling generate for a wrong protoc-gen-go overwrites the
        # already-verified buf; the recheck from the top must catch a
        # wrong buf produced by that reinstall.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate",
            present=present[:3],
            version_output={"protoc-gen-go": "protoc-gen-go v0.0.1"},
            produce_wrong_once=("buf",),
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("buf version mismatch", result.stderr)
        self.assertEqual(path_entries, [])
        self.assertEqual(env_entries, [])

    def test_freshly_installed_wrong_version_fails_before_cache_save(self):
        # Reinstall cannot fix a producer that keeps emitting the wrong
        # version; that must fail before PATH, GO_BIN or cache save.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate", produce_wrong=("protoc-gen-go",)
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("protoc-gen-go version mismatch", result.stderr)
        self.assertEqual(len(calls), 2)
        self.assertEqual(path_entries, [])
        self.assertEqual(env_entries, [])

    def test_buf_version_without_leading_v_is_normalized(self):
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generate", buf_version_env="1.76.0"
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("buf=v1.76.0", calls[0])
        self.assertEqual(env_entries[1], "BUF_VERSION=v1.76.0")

    def test_golangci_toolchain_version_is_terminated(self):
        # go1.27.55 must not pass for go1.27.5: the anchor needs a
        # terminator after the toolchain version, so this reinstalls.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "lint",
            present=("golangci-lint",),
            version_output={
                "golangci-lint": "golangci-lint has version 2.16.0 "
                "built with go1.27.55"
            },
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 1)
        self.assertTrue(calls[0].startswith("tools/lint "))

    def test_validate_inputs_step_executes(self):
        script = install_tools_script("Validate inputs")
        cases = (
            ({"GO_VERSION": "1.27", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "generate"}, False),
            ({"GO_VERSION": "latest", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "generate"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "latest",
              "TOOLS_INPUT": "generate"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "generate,lint"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "1.76.0",
              "TOOLS_INPUT": "generate-lint"}, True),
            ({"GO_VERSION": "1.27.5rc1", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "generate"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": ""}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "bogus"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "generat?"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "generate-generate"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "lint-generate"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "generate lint"}, False),
            ({"GO_VERSION": "01.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": "generate"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0-a..b",
              "TOOLS_INPUT": "generate"}, False),
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0-01",
              "TOOLS_INPUT": "generate"}, False),
        ) + tuple(
            ({"GO_VERSION": "1.27.5", "BUF_VERSION": "v1.76.0",
              "TOOLS_INPUT": tools}, True)
            for tools in (
                "generate", "lint", "mockgen", "generate-lint",
                "generate-mockgen", "lint-mockgen",
                "generate-lint-mockgen",
            )
        )
        for env, ok in cases:
            with self.subTest(env=env):
                with tempfile.TemporaryDirectory() as cwd:
                    # A checkout file named "generate" must not make
                    # the glob input "generat?" valid.
                    (Path(cwd) / "generate").write_text("", encoding="utf-8")
                    result = subprocess.run(
                        ["bash", "-c", "IFS=:;\n" + script],
                        cwd=cwd,
                        env={**os.environ, **env},
                        capture_output=True,
                        text=True,
                        check=False,
                    )
                self.assertEqual(result.returncode == 0, ok, result.stderr)

    def test_install_without_binaries_fails_before_cache_save(self):
        result, calls, path_entries, env_entries, version_calls = self.run_install("generate", produce=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("did not produce .bin/buf", result.stderr)

    def test_unknown_or_empty_subset_fails_loud(self):
        for tools in ("", "   ", "\t", "generate bogus", "all"):
            with self.subTest(tools):
                result, calls, path_entries, env_entries, version_calls = self.run_install(tools)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("setup-go-env:", result.stderr)
                self.assertEqual(calls, [])
                # Rejected before publishing .bin on PATH or GO_BIN.
                self.assertEqual(path_entries, [])
                self.assertEqual(env_entries, [])
        # Glob characters must not expand against checkout filenames:
        # a file named "generate" does not make "generat?" valid.
        result, calls, path_entries, env_entries, version_calls = self.run_install(
            "generat?", extra_files=("generate",)
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("unknown tool subset 'generat?'", result.stderr)
        self.assertEqual(calls, [])
        self.assertEqual(path_entries, [])

    def test_action_contract(self):
        action = setup_action_text()
        # Default is the subset every Go job needs; lint opts in.
        self.assertIn("default: 'generate'", action)
        # Setup neither regenerates stubs nor installs every tool.
        self.assertNotIn("make dependencies", action)
        self.assertNotIn("make tools\n", action)
        # Only the module cache may partially restore; a partial tools
        # restore plus skip-on-present would run stale binaries.
        # Any spelling: a scalar restore-keys is as much a fallback.
        self.assertEqual(
            sum(
                1
                for line in action.splitlines()
                if line.strip().startswith("restore-keys:")
            ),
            1,
        )
        # The harness supplies env itself, so pin the action's mapping.
        # Both steps need the mapping; the harness supplies env itself,
        # so deleting it from either step must fail here.
        self.assertEqual(action.count("TOOLS_INPUT: ${{ inputs.tools }}"), 2)
        self.assertEqual(
            action.count("BUF_VERSION: ${{ inputs.buf-version }}"), 2
        )
        self.assertEqual(
            action.count("GO_VERSION: ${{ inputs.go-version }}"), 2
        )
        # Exact key pins subset, Go and buf versions, OS/arch and every
        # file that decides a binary version; save only after install.
        for fragment in (
            "actions/cache/restore@v6.1.0",
            "actions/cache/save@v6.1.0",
            "runner.arch",
            "inputs.go-version",
            "inputs.buf-version",
            "hashFiles('Makefile', 'tools.go', 'go.mod', 'go.sum', '.github/actions/setup-go-env/action.yaml')",
            "if: steps.tools-cache.outputs.cache-hit != 'true'",
            "key: ${{ steps.tools-cache.outputs.cache-primary-key }}",
        ):
            self.assertIn(fragment, action)
        self.assertLess(
            action.index("Install requested tools"),
            action.index("Save tools directory"),
        )
        self.assertLess(
            action.index("Set up Go"),
            action.index("Install requested tools"),
        )
        self.assertLess(
            action.index("Restore tools directory"),
            action.index("Install requested tools"),
        )
        self.assertEqual(action.count("path: ./.bin"), 2)
        self.assertIn("id: tools-cache", action)
        self.assertNotIn("replace(", action)
        self.assertIn(
            "key: ${{ runner.os }}-${{ runner.arch }}-bindir-v2-"
            "${{ inputs.tools }}-go-${{ inputs.go-version }}"
            "-buf-${{ startsWith(inputs.buf-version, 'v') && inputs.buf-version || format('v{0}', inputs.buf-version) }}-"
            "${{ hashFiles('Makefile', 'tools.go', 'go.mod', 'go.sum', '.github/actions/setup-go-env/action.yaml') }}",
            action,
        )
        # Floating version inputs fail before setup or caching.
        self.assertIn("Validate inputs", action)
        self.assertLess(
            action.index("Validate inputs"),
            action.index("Set up Go"),
        )
        self.assertIn("is not an exact pin", action)
        # No glob expansion, no masked version failures.
        self.assertIn("set -f", install_tools_script())
        self.assertNotIn("|| true", install_tools_script())
        self.assertIn("go-version: ${{ inputs.go-version }}", action)
        self.assertIn("cache: false", action)
        self.assertIn("default: '1.27.5'", action)
        self.assertIn("default: 'v1.76.0'", action)
        go_mod = (ROOT / "go.mod").read_text(encoding="utf-8")
        self.assertIn("go 1.27.5", go_mod)

    def test_workflow_requests(self):
        workflow = workflow_text()
        self.assertEqual(workflow.count("uses: ./.github/actions/setup-go-env"), 5)
        # Only the lint job asks for golangci-lint; no job asks for mockgen.
        self.assertEqual(workflow.count("tools: generate-lint"), 1)
        self.assertEqual(workflow.count("\n          tools:"), 1)
        self.assertNotIn("mockgen", workflow)
        lint_job = workflow.split("\n  lint:\n", 1)[1].split("\n  build:\n", 1)[0]
        self.assertIn("tools: generate-lint", lint_job)
        for job, following in (
            ("build", "proto-generated"),
            ("test", "integration"),
            ("integration", "integration-complete"),
        ):
            section = workflow.split(f"\n  {job}:\n", 1)[1].split(
                f"\n  {following}:\n", 1
            )[0]
            self.assertIn("uses: ./.github/actions/setup-go-env", section)
        # Setup precedes the make step that consumes its tools, in
        # every job, not only the proto job.
        for job, following, make_step in (
            ("lint", "build", "run: make lint"),
            ("build", "proto-generated", "run: make build/all"),
            ("test", "integration", "make test/short"),
            ("integration", "integration-complete", "make test/integration"),
            ("proto-generated", "test", "run: make generate"),
        ):
            with self.subTest(job=job):
                section = workflow.split(f"\n  {job}:\n", 1)[1].split(
                    f"\n  {following}:\n", 1
                )[0]
                self.assertLess(
                    section.index("uses: ./.github/actions/setup-go-env"),
                    section.index(make_step),
                )
        # The proto job regenerates explicitly before checking freshness,
        # since setup no longer does it as a side effect.
        proto_job = workflow.split("\n  proto-generated:\n", 1)[1].split(
            "\n  test:\n", 1
        )[0]
        self.assertLess(
            proto_job.index("run: make generate"),
            proto_job.index("Verify generated protobuf stubs are committed"),
        )

    def test_makefile_subsets(self):
        makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
        self.assertIn("GO_BIN?=$(CURDIR)/.bin", makefile)
        for name in (
            "env", "node", "mkdir", "go", "pwd", "test", "printf",
            "echo", "[", "buf", "rm", "kubectl", "python3",
            "command", "true",
        ):
            self.assertIn(f"override BASH_FUNC_{name}%% :=", makefile)
        self.assertIn("override SHELLOPTS :=", makefile)
        self.assertIn("override BASHOPTS :=", makefile)
        self.assertIn("tools: tools/generate tools/lint tools/mockgen", makefile)
        self.assertIn("mockgen: tools/mockgen", makefile)
        generate = makefile.split("\ntools/generate:\n", 1)[1].split(
            "\ntools/lint:\n", 1
        )[0]
        for fragment in (
            "buf/cmd/buf@${BUF_VERSION}",
            "protoc-gen-go@${PROTOC_GEN_GO_VERSION}",
            "protoc-gen-go-grpc@${PROTOC_GEN_GO_GRPC_VERSION}",
        ):
            self.assertIn(fragment, generate)
        self.assertNotIn("golangci-lint", generate)
        self.assertNotIn("mockgen", generate)
        lint = makefile.split("\ntools/lint:\n", 1)[1].split(
            "\ntools/mockgen:\n", 1
        )[0]
        self.assertIn("golangci-lint@${GOLANGCI_LINT_VERSION}", lint)
        self.assertNotIn("buf@", lint)
        self.assertNotIn("mockgen", lint)
        # Every install lands in GO_BIN at a pinned or module-derived
        # version; no floating latest anywhere in the subsets.
        for line in makefile.splitlines():
            if "go install " in line:
                self.assertIn("GOBIN=${GO_BIN} go install ", line)
                self.assertNotIn("@latest", line)
        self.assertIn(
            "PROTOC_GEN_GO_VERSION=$(shell unset -f go env 2>/dev/null; "
            "go list -m -f '{{.Version}}' google.golang.org/protobuf)",
            makefile,
        )
        self.assertIn(
            "MOCKGEN_VERSION=$(shell unset -f go env 2>/dev/null; "
            "go list -m -f '{{.Version}}' go.uber.org/mock)",
            makefile,
        )
        for subset in ("generate", "lint", "mockgen"):
            self.assertIn(f"tools/versions/{subset}:", makefile)
        for fragment in (
            "'buf ${BUF_VERSION}'",
            '"protoc-gen-go $$protoc"',
            "'protoc-gen-go-grpc ${PROTOC_GEN_GO_GRPC_VERSION}'",
            "'golangci-lint ${GOLANGCI_LINT_VERSION}'",
            '"mockgen $$mockgen"',
        ):
            self.assertIn(fragment, makefile)
        self.assertIn("BUF_VERSION?=v1.76.0", makefile)
        self.assertIn("GOLANGCI_LINT_VERSION?=v2.16.0", makefile)
        self.assertIn("PROTOC_GEN_GO_GRPC_VERSION?=v1.6.2", makefile)
        mockgen = makefile.split("\ntools/mockgen:\n", 1)[1].split(
            "\n.PHONY: mockgen\n", 1
        )[0]
        self.assertIn("mock/mockgen@${MOCKGEN_VERSION}", mockgen)
        self.assertNotIn("buf@", mockgen)
        self.assertNotIn("golangci-lint", mockgen)
        # Every tools.go import must be installed by some subset; the old
        # grep loop picked new imports up automatically, explicit subsets
        # would otherwise omit one silently.
        tools_go = (ROOT / "tools.go").read_text(encoding="utf-8")
        for imported in re.findall(r'_ "([^"]+)"', tools_go):
            self.assertIn(f"go install {imported}@", makefile)


class IntegrationProfileValidationTests(unittest.TestCase):
    """Execute the score step's validator against mutated profile trees."""

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "integration"
        for shard in EXPECTED_SHARDS:
            directory = self.root / f"coverage-integration-{shard}"
            directory.mkdir(parents=True)
            (directory / "coverage.out").write_text(
                "mode: atomic\n"
                f"{MODULE}/internal/pkg/{shard}/thing.go:10.20,12.2 3 1\n",
                encoding="utf-8",
            )
        self.script = profile_validator_script()

    def validate(self):
        return subprocess.run(
            [sys.executable, "-", str(self.root)],
            input=self.script,
            text=True,
            capture_output=True,
            timeout=30,
        )

    def profile(self, shard: str) -> Path:
        return self.root / f"coverage-integration-{shard}" / "coverage.out"

    def test_named_shards_validate_in_order(self):
        result = self.validate()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(
            result.stdout.splitlines(),
            [str(self.profile(shard)) for shard in EXPECTED_SHARDS],
        )

    def test_validator_accepts_real_go_coverprofile_shapes(self):
        # Multi-package -coverpkg runs repeat block locations across test
        # binaries, and Go emits zero-statement blocks. Both are valid;
        # the merge step sums repeats and rejects contradictions.
        block = f"{MODULE}/internal/pkg/workflows/thing.go:10.20,12.2"
        self.profile("workflows").write_text(
            "mode: atomic\n"
            f"{block} 3 1\n"
            f"{block} 3 0\n"
            f"{MODULE}/internal/pkg/workflows/empty.go:72.31,72.31 0 0\n",
            encoding="utf-8",
        )
        result = self.validate()
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_validator_rejects_bad_profile_trees(self):
        def missing():
            self.profile("jobs").unlink()
            self.profile("jobs").parent.rmdir()

        def unexpected_shard():
            extra = self.root / "coverage-integration-extra"
            extra.mkdir()
            (extra / "coverage.out").write_text(
                self.profile("jobs").read_text(encoding="utf-8"), encoding="utf-8"
            )

        def stray_file():
            (self.root / "notes.txt").write_text("stray", encoding="utf-8")

        def extra_file_in_shard():
            (self.profile("users").parent / "extra.out").write_text(
                "mode: atomic\n", encoding="utf-8"
            )

        def mode_only():
            self.profile("native").write_text("mode: atomic\n", encoding="utf-8")

        def empty():
            self.profile("native").write_text("", encoding="utf-8")

        def only_zero_statement_blocks():
            self.profile("native").write_text(
                "mode: atomic\n"
                f"{MODULE}/internal/pkg/native/empty.go:72.31,72.31 0 0\n",
                encoding="utf-8",
            )

        def malformed_block():
            self.profile("jobs").write_text(
                "mode: atomic\nnot a block\n", encoding="utf-8"
            )

        def second_mode():
            text = self.profile("users").read_text(encoding="utf-8")
            self.profile("users").write_text(text + "mode: atomic\n", encoding="utf-8")

        def symlinked_shard():
            target = self.profile("jobs").parent
            moved = self.root / "moved-jobs"
            target.rename(moved)
            try:
                target.symlink_to(self.profile("native").parent, target_is_directory=True)
            except OSError:
                moved.rename(target)
                self.skipTest("symlinks unavailable")
            # The moved directory is itself unexpected, so remove it: the
            # symlink alone must be what the validator refuses, since it
            # would score the native profile twice under two shard names.
            (moved / "coverage.out").unlink()
            moved.rmdir()

        def hardlinked_shard():
            # Two shard names, one file: scoring it twice would double
            # count one shard and lose the other.
            self.profile("jobs").unlink()
            try:
                self.profile("jobs").hardlink_to(self.profile("native"))
            except OSError:
                self.skipTest("hardlinks unavailable")

        mutations = {
            "missing shard": missing,
            "hardlinked shard": hardlinked_shard,
            "unexpected shard": unexpected_shard,
            "stray file": stray_file,
            "extra file in shard": extra_file_in_shard,
            "mode only, no blocks": mode_only,
            "empty profile": empty,
            "only zero-statement blocks": only_zero_statement_blocks,
            "malformed block": malformed_block,
            "second mode line": second_mode,
            "symlinked shard": symlinked_shard,
        }
        for label, mutate in mutations.items():
            with self.subTest(label):
                self.setUp()
                mutate()
                result = self.validate()
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("validation failed", result.stderr)


if __name__ == "__main__":
    unittest.main()
