# Coverage and CRAP reporting

This describes how coverage reports become CRAP scores and pull-request feedback.
CI enforces an absolute whole-scope gate over every inventoried function and
checks changed functions for regressions. The scope is
handwritten application and repository tooling code; unsupported formats remain explicitly unscored.

The sources of truth for this pipeline are [`.github/workflows/ci.yaml`](../.github/workflows/ci.yaml),
[`scripts/coverage/crap_report.py`](../scripts/coverage/crap_report.py),
[`scripts/coverage/pr_report.py`](../scripts/coverage/pr_report.py),
[`scripts/coverage/completion_report.py`](../scripts/coverage/completion_report.py),
[`scripts/coverage/ci_report.py`](../scripts/coverage/ci_report.py), and the `Makefile`
coverage targets. Where this page and those files disagree, those files are correct. For how to
read the output and decide what to do about it, see
[crapper-assessment.md](crapper-assessment.md).

## What runs where

| Job | Command | Uploads |
| --- | --- | --- |
| `test` | `make test/short COVERPROFILE=target/coverage-inputs/unit/coverage.out` | `coverage-unit` |
| `integration` (4 shards) | `make test/integration COVERPROFILE=target/coverage-inputs/integration/coverage.out INTEGRATION_PACKAGES=<shard packages>` | `coverage-integration-<shard>`, `coverage-command-native` (native shard) |
| `dashboard` | `cd dashboard && npm run test:coverage`, plus `make dashboard/wasm-coverage` for the js/wasm command | `coverage-dashboard`, `coverage-wasm` |
| `static-site` | `cd static && npm run test:coverage` when that script exists | `coverage-static` |
| `coverage` | `make coverage/tooling`, then `python scripts/coverage/crap_report.py ...` | `crap-report`, including raw Python LCOV/JSON |

Coverage rides along with the test runs that already gate the build. The `COVERPROFILE`
variable adds `-covermode=atomic -coverprofile=... -coverpkg=<application packages>` to the
same `go test` invocation; there is no second run of any suite. `npm run test:coverage` is
`vitest run --coverage` with the JSON, LCOV, and text-summary reporters, so it is the
existing `npm test` gate plus the LCOV report. The `coverage` job needs `test`,
`integration`, `dashboard`, and `static-site`; it runs the script's own tests, downloads their test-driver, native-command and dashboard
artifacts, and scores the profiles without a Go or Node toolchain.

The integration launcher gives each package binary its own Testcontainers/Ryuk
session before the binary starts, so parallel packages do not reuse the same
reaper. Local runs default to one package at a time and every package; CI runs
four shards in parallel, each with four-way package parallelism, balanced by
measured package times with `cmd/server` (every command's native-process tests)
alone in its shard. `INTEGRATION_PACKAGES` selects a shard's package subset and
the target refuses entries outside the discovered package set; a workflow test
pins every package the selector can reach to exactly one of the four named
shards, each with a non-empty package list and a non-empty pre-pull image list.
The selector is the Makefile's unanchored `-run TestIntegration`, so the guard
counts any `Test` function whose name contains `TestIntegration` anywhere,
however the declaration is indented, and any string literal containing it,
since subtest names reach `t.Run` through tables, variables and formatting a
scanner cannot follow exactly. That over-includes on purpose: a package in a
shard unnecessarily costs a slot, while a package in no shard loses its
integration tests silently. An empty shard package list would be worse than
useless, because the Makefile treats empty `INTEGRATION_PACKAGES` as every
discovered package, so the guard rejects it outright.
Override `INTEGRATION_PARALLELISM` to select a bound suitable for the available
Docker CPU and memory. Python is required for the launcher. Every selected
package still runs with race detection and fresh execution; unit package
parallelism is unchanged. The coverage job downloads all four shard profiles
and repeats `--go-integration` per shard; the merge sums their hits with the
unit and native profiles. Before scoring, the score step validates the
downloaded tree by shard name: exactly the four expected
`coverage-integration-<shard>` directories, each holding only `coverage.out`,
with a mode line, at least one coverage block with statements, and no
duplicate profile path. Repeated block locations and zero-statement blocks
are legitimate coverprofile output and pass; the merge sums repeats and
rejects contradictory statement counts. A missing shard beside an unexpected one, or a
mode-only profile the merge would score as nothing, fails there instead of
passing a count and size check.

Native command integration tests build instrumented real binaries and collect their
`GOCOVERDIR` counters, including calls that terminate through `main` and `os.Exit`.
They select the same application package trees as the test drivers. PostgreSQL-backed
cases verify readiness, occupied ports, partial startup and signal-driven shutdown;
other cases verify real configuration and dependency errors.

With `COVERPROFILE` enabled, the integration target exports
`CHRONOVERSE_COMMAND_COVERAGE_DIR` as the absolute
`target/coverage-inputs/command-native` directory. The target clears that directory
before the run, so profiles describe only the current execution while tests for the
same command still accumulate their counters together. Each command writes an atomic
`<command>/coverage.out` using `go tool covdata textfmt`. CI retains those profiles
separately and requires one for every tracked `cmd/*/main.go` before scoring.
Repeat `--go-native <profile>` when invoking the scorer directly; `make coverage/crap`
includes available native profiles automatically. The schedule preview command (`cmd/wallcron-wasm`) is js/wasm-only, so
native package discovery cannot see it and no native process runs it.
The dashboard job runs its tests under Node through
`make dashboard/wasm-coverage` and uploads the atomic profile as
`coverage-wasm`; the coverage job downloads it into the native command
profile tree, where the same per-command requirement scores it.
Native hits supplement, rather than
replace, the unit and integration profiles. Missing files, incompatible block shapes
and mismatched modes fail the merge; a passing subprocess cannot silently discard
its coverage. Without coverage collection the tests still verify their
native counters under `target/native-coverage/<pid>/<command>`, cleared on
first use in each test process.

Every Go job must use the same `-covermode`: the Makefile defaults `COVERMODE` to `atomic`
because the race detector needs atomic counters, and summing atomic hit counts is what the
merge step defines. Overriding it is possible, but the merge refuses profiles that disagree,
and any two jobs must pass the same value.

## Local commands

Everything runs against profiles already on disk; nothing here reruns a suite unless you ask
it to. Integration coverage needs a running Docker daemon.

```sh
# 1. Unit coverage.
make test/short COVERPROFILE=target/coverage-inputs/unit/coverage.out

# 2. Integration coverage.
make test/integration COVERPROFILE=target/coverage-inputs/integration/coverage.out

# 3. Dashboard coverage, including the js/wasm command profile.
make dashboard/wasm-coverage
cd dashboard && npm ci && npm run test:coverage && cd ..

# 4. Tooling coverage (coverage.py, tree-sitter-language-pack and PyYAML are pinned in CI).
make coverage/tooling PYTHON=/path/to/venv/bin/python

# 5. Run static test:coverage when installed; absent input is reported unmeasured.
# 6. Merge, root, and score, using an interpreter that has the pinned crapper:
#    make coverage/crap PYTHON=/path/to/venv/bin/python
```

### Installing the pinned crapper

`crapper` is not vendored, and its revision is part of the reproducibility contract. Read the
revision out of the reporting script instead of copying it into a command, so the install
follows a deliberate bump rather than drifting from it. The `sed` below extracts the 40-character
commit hash from `CRAPPER_REVISION` and passes it as a pip argument rather than evaluating it;
if the constant is renamed or reformatted, `sed` prints nothing and the install fails on an
empty revision rather than silently pinning something else. It needs `git` on `PATH` for the
`git+https` URL, and the `venv` module (`python3-venv` on Debian) to create the environment.
The environment is created outside the work tree, because `.venv` is not in `.gitignore` and an
untracked dependency tree would otherwise show up in `git status`:

```sh
CRAPPER_VENV="${HOME}/.venvs/chronoverse-crapper"
python3 -m venv "$CRAPPER_VENV"
"$CRAPPER_VENV/bin/python" -m pip install \
  "coverage==7.18.1" "tree-sitter-language-pack==1.29.0" "PyYAML==6.0.5" \
  "crapper @ git+https://github.com/unclebob/crapper@$(sed -n 's/^CRAPPER_REVISION = "\([0-9a-f]\{40\}\)"$/\1/p' scripts/coverage/crap_report.py)"

make coverage/crap PYTHON="$CRAPPER_VENV/bin/python"
```

`tree-sitter-language-pack` stays at 1.29.0 even though 2.4.0 is current:
2.x removed the `download` and `get_parser` APIs the pinned crapper imports,
so the pin is load-bearing. Bump it only with a crapper revision that no
longer uses those APIs, and re-run the coverage script tests when doing so.

If you would rather keep the environment in the work tree, add `.venv` to `.gitignore` first.

Expect the scores to move when the revision is bumped, and bump it deliberately. The revision
appears in two places, this script's `CRAPPER_REVISION` and the install step in
`.github/workflows/ci.yaml`. Nothing asserts that they match, so change both in one commit;
otherwise local runs and CI silently score different code.

## What the report writes

`make coverage/crap` writes three files and prints the worst scores first:

| Path | Contents |
| --- | --- |
| `.metrics/crap-report.txt` | crapper's own table, worst CRAP first |
| `.metrics/crap.edn` | crapper's snapshot in the shape `uml-viewer` reads |
| `.metrics/inventory.csv` | one row per function, with source lines and whether a coverage record matched |
| `.metrics/scope.json` | scored source list, all other tracked files, missing measurements and supplied suite inputs |

The inventory has a `coverage_recorded` column with `yes` or `no`, and its stdout summary
separates the functions that matched a record from the functions no report mentions.
crapper substitutes 0% for a function no report mentions, which is the right input to the
formula but hides the difference between "measured 0%" and "never measured". The column and
the summary keep them apart.

Intermediate reports land where crapper looks for them by design, so the native
`crapper --use-existing-coverage` command reads the same files. Its default source walk
includes the static site and generated code; pass the application source list when comparing
its scores with this pipeline:

```
target/coverage/go/coverage.out                      merged Go profile
target/coverage/typescript/dashboard/lcov.info        dashboard LCOV, rooted at the repository
target/coverage-inputs/{unit,integration}/           the raw per-job profiles
```

To run the native tool with the same source scope, copy the pipeline snapshot aside
first, because the native run overwrites it:

```sh
cp .metrics/crap.edn .metrics/application-crap.edn
"$CRAPPER_VENV/bin/python" - <<'PYTHON'
from pathlib import Path
import subprocess
import sys
sys.path.insert(0, "scripts/coverage")
from crap_report import handwritten_sources, tracked_files
root = Path.cwd()
files = handwritten_sources(root, tracked_files(root))
crapper = str(Path(sys.executable).parent / "crapper")
subprocess.run([crapper, "--use-existing-coverage", *map(str, files)], check=True)
PYTHON
```

`make coverage/crap` is what puts the pipeline snapshot back in `.metrics/crap.edn`, so
run it again before repeating the comparison. The native tool rewrites only
`.metrics/crap.edn`; the inventory and text report remain pipeline outputs. Compare
function identities and values, rather than snapshot ordering.

`target/coverage` and `.metrics` are gitignored. Do not commit them.

## Merging the Go profiles

`scripts/coverage/crap_report.py` refuses to merge profiles it cannot trust:

- every profile must carry a `mode:` header naming one of `set`, `count`, `atomic`, and
  every profile in one merge must agree on it;
- a block described twice must agree on its statement count, inside one profile as much as
  across two. Disagreement means the profiles came from different builds, and summing them
  would report coverage for code neither build ran;
- every block must name a file inside a module some `go.mod` in the work tree declares. Two
  `go test` runs pointed at the same `-coverprofile` path write that file at once, and their
  blocks interleave: a spliced path still has three fields, so it parses, becomes a block no
  source matches, and leaves the intact block holding only one run's hits. That under-reports
  coverage with nothing to notice it, so it is refused instead. Give each run its own output
  file;
- hit counts are added across blocks, because CRAP only asks whether a block was entered at
  all;
- the merged report and every LCOV crapper would read are deleted first, so a profile left by
  an earlier run cannot be merged in by accident. Inputs are resolved against `--repo-root`
  rather than the working directory, and both an input this run would clear and one that does
  not exist are refused *before* anything is deleted, so a mistyped path cannot cost you the
  last report. The per-job inputs are staged under `target/coverage-inputs`, outside
  everything that is cleared.

Run the script's own tests with the same interpreter that has `crapper` installed:

```sh
"$CRAPPER_VENV/bin/python" -m unittest discover -s scripts/coverage -t scripts/coverage
```

An interpreter without `crapper` installed fails to import it, since the script imports it
at module level.

## Dashboard coverage scope

Vitest reports only the files a test imported unless `coverage.include` names them.
`dashboard/vitest.config.ts` names `src/**/*.{ts,tsx}` explicitly and excludes only test
files, type declarations, and `__tests__` directories, so every application source under
`dashboard/src` is reported at its real coverage. Naming the sources raises the denominator
to the whole application instead of the subset a test happened to import, so the headline
percentage can fall with no line of behaviour changing. Compare a percentage only against
another percentage measured over the same set of sources; a scope change and a behaviour
regression look identical from the number alone.

## What the score covers, and what it does not

Scope is the tracked handwritten sources crapper can parse, including the static site and
Python tooling, minus tests,
and generated code: files carrying Go's generated-code marker (`// Code generated ... DO NOT
EDIT.`) and everything under `pkg/proto/` are left out. crapper's own skip list removes
build output, dependency trees, and report directories. The source directories
`scripts/ci/`, `scripts/coverage/`, `scripts/test/`, and `scripts/timezone/` are explicitly distinguished from generated
coverage output and test suites; test filenames and nested test/output directories remain excluded.
`git ls-files` is the starting
set, so untracked output never enters. The snapshot and the inventory are built from that
one list, so they always describe the same scope.

Limits worth stating plainly:

- CRAP is `CC² × (1 − coverage)³ + CC`. It combines one complexity number with one coverage
  number and says nothing else. It is a ranking aid, not a quality grade, and the two inputs
  are not comparable across languages.
- Go coverage is statement coverage from `go test -coverprofile`. TypeScript coverage is LCOV,
  scored from a function's branch records when its span has any and from line hits otherwise.
  A matched Go record can hold zero hits, and a file that matched a report can still contain a
  function with no statements in its span, which reads as 0%.
- Every Go job tests and instruments the same package set: `cmd/`, `internal/`, and `pkg/`. A
  call made from another package's tests is recorded. Broader instrumentation corrects
  measurement rather than adding tests, so a percentage that rises here is not new coverage
  evidence. Discovery stops the build when `go list ./...` reports a package no required tree
  covers, so a new top-level tree cannot land untested; the Go files under `node_modules` are
  the known exception and stay out.
- crapper recognises named functions and methods, plus top-level arrow functions in
  TypeScript. Other nested callbacks stay inside the enclosing function, so one entry can
  stand for a lot of decisions.
- Static-site functions remain in the inventory even when their coverage suite is absent.
  CI collects `static/coverage/lcov.info` once `test:coverage` is present; missing suite input
  means unmeasured, not measured zero or full coverage. Its build/document checks still run.
- Python tooling uses pinned coverage.py with branch tracking and repository-rooted LCOV.
  Its raw JSON preserves statement and branch totals separately; Crapper uses branch records
  when available. Subprocesses need their own instrumentation: an uninstrumented launcher
  remains visible at zero coverage instead of being dropped.
- Not assessed at all: SQL, YAML and Compose/Kubernetes configuration, shell scripts,
  protobuf definitions, MDX content, and CSS.
- Not assessed: runtime performance. Nothing here measures latency, throughput, memory, or
  query plans. Statements about those need workload measurements.

For what to do about a given score, see [crapper-assessment.md](crapper-assessment.md).

The absolute whole-scope gate applies to every inventoried function: unchanged
debt fails a pull request just as newly introduced debt does.
Judge improvements by behaviour tests and real simplification, not by removing useful
guards to lower a score.


## Pull-request feedback and regression checks

The CRAP job writes a GitHub Actions summary and uploads the complete inventory,
comparison and raw reports as the `crap-report` artifact. Reports are retained for
90 days. For pull requests from the same repository, it also maintains one bot
comment with before/after metrics and a link to the workflow run. It does not edit
the author's PR description. Forks still receive the summary and artifact; their
read-only tokens do not publish comments.

The baseline must come from a successful CRAP job on a push to `main`
at the PR's exact base commit. Metadata verifies the source revision, scoring
revision, report scope and inventory checksum. The report distinguishes the PR
head from the merge commit actually tested by CI. A stale run cannot replace the
comment for a newer PR head or base.

Changed production line ranges identify affected functions for the regression
comparison. The absolute gate separately evaluates the complete inventory, so a
tests-only change that drops an untouched function below 100% coverage or to
CRAP 30 or above still fails. Unique path, namespace and name
identities pair before/after results; ambiguous identities and renames are reported
as uncomparable rather than guessed from line order. An incomplete comparison
fails the check and requires resolving the ambiguous identities or rename before
merging. Deleted functions remain
visible without being treated as coverage losses.

For comparable changed functions, CI fails when:

- Measured coverage falls by more than 0.01 percentage points.
- A previously measured function loses its coverage record.
- CRAP rises by more than 0.01 and the resulting score is at least 30.
- A newly added function has no coverage record or has CRAP of at least 30.

A CRAP increase below 30 remains visible without blocking a fully tested change
under this regression gate. Existing high scores that stay unchanged or improve
do not fail the regression gate either, but they do fail the absolute
whole-scope gate described below. These checks do not replace logical review of tests, unsupported paths or production
behaviour. No score should be improved by deleting required error handling.

If an exact, compatible baseline is unavailable, including during initial rollout
or after artifact expiration, the report explicitly marks comparison unavailable.
It publishes current metrics but makes no claim that regressions were ruled out.
Missing coverage records are distinct from measured zero, and function counts or
averages are not presented as overall statement coverage.

A regression, or any absolute-gate debt, makes the `CRAP report` check fail. Repository rules must require
that check to enforce it before merging; release-job dependencies are unchanged.

Comment publication is best-effort: GitHub API failures cannot turn a successful
comparison into a failed gate. The job summary and artifact retain the results.
New PR runs cancel older runs for that PR; main-branch reports use separate
concurrency groups per commit so later pushes do not cancel baseline collection.
A rerun (attempt 2 or later) gets its own workflow and report concurrency
groups, keyed by run id and attempt, so a new push neither replaces it while
pending nor is cancelled by it. Every artifact upload sets `overwrite: true`,
so a rerun replaces the previous attempt's artifact instead of failing on the
immutable name after its tests passed.

Whole-scope debt tables list high-CRAP, partially covered and unmeasured functions,
including unchanged code. The PR comment and job summary show bounded tables with total
counts; the JSON artifact retains all rows. CI emits the same bounded inventory as a
revision-bound check annotation, readable through the GitHub API when artifact downloads
are unavailable. Any row in these tables fails the absolute whole-scope gate;
they do not change the regression comparison itself.

## Expanding measurement scope

Report metadata versions the measured scope. A scope or scorer change invalidates older
baselines rather than treating newly inventoried functions as previously tested or untested.
The first compatible main report establishes the new baseline; an unavailable comparison
is reported explicitly and does not prove absence of regressions. The absolute
whole-scope gate below needs no baseline and still applies to that revision.
`.metrics/scope.json` keeps unsupported configuration, content, shell and generated/test
files visible for separate contract validation; those files do not acquire a fabricated CRAP score.

The check annotations include a bounded human debt summary and a compressed,
paginated JSON envelope for the complete current debt inventory. GitHub retains
ten notices per step, so at most nine machine pages follow the human summary.
Pages titled `Whole-scope inventory JSON N/M` carry the tested revision and page
position. Fetch every API pagination page, require the same tested revision on
all chunks and every position from 1 through M exactly once, and reject partial,
duplicate or mixed-revision exports before using any numbers. Concatenate the
body after each two-line header and parse the JSON envelope. Its `encoding` is
`zlib-base64`: base64-decode its `payload`, decompress it with zlib, then parse
the resulting JSON document. Verify the document's provenance and totals.

The decoded document contains every high-CRAP, partial-coverage and unmeasured
row; categories can overlap. Compression preserves identities and metrics.
If an export cannot fit nine bounded pages, CI explicitly reports it unavailable
and retains the complete report artifact instead of emitting partial JSON.
This export leaves the human PR comment bounded and makes no comparison or
repository completion claim.

The job also publishes an absolute completion report in
`target/coverage/completion.json` and the job summary, and enforces it as a
gate. It evaluates all inventory functions, including unchanged functions,
against measured 100% coverage and CRAP strictly below 30. Missing scope
metadata, missing required measurement inputs, duplicate identities and empty
inventories are explicit blockers. Any function below the policy, or any
blocker, fails the `CRAP report` check directly, no baseline or regression
required, in addition to the changed-function regression gate. Enforcement is
deferred until after the summary, PR comment and report artifact publish, so a
failing run still retains the full debt report. The job also runs when a
prerequisite job fails or is skipped, and fails itself in that case: a skipped
required check could otherwise satisfy branch protection, and profiles from a
failed prerequisite are missing or partial, so no report is scored or
published from them.

Function percentages cannot establish repository statement/line or branch totals.
The completion report therefore marks those totals and infrastructure/unsupported
language contract evidence unavailable. Even a clean function inventory does not
establish repository completion; the gate covers the measured function inventory
only.

## CI timings and failure reports

`scripts/ci/timings.py` measures pull request CI from Actions run history:
wall, queue and per-job execution at p50/p95 (nearest-rank), passing and
failing runs separately, with cancelled, unfinished and rerun attempts
dropped and counted. The `CI timings` workflow runs weekly and on manual
dispatch, off the pull request critical path, and publishes the table to
its job summary plus a `ci-timings` JSON artifact. Pull requests to main
run it for changes under `scripts/ci/` or to the timings workflow.
Budgets warn once at least ten passing wall times are available.
The sample weights runs, including repeated pushes, and groups jobs by
display name across workflow changes. Check for changes in job scope
before comparing distributions. Job wait runs from job creation to start.
Dependencies can finish before creation. Run queue spans creation to
`run_started_at`, where wall time begins. Wall time ends at `updated_at`,
an approximation of completion. The JSON artifact carries
its generation time, the sample date range, the budget values and any
budget warnings, so it stands alone without the job summary. A transient
rate limit or 5xx from the Actions API is retried once, honoring
`Retry-After` up to a cap; other 4xx responses fail fast.

`scripts/ci/failure_report.py` turns a failed job into a structured
report: versioned JSON artifact, `file:line` annotations where the log
carries a repo-relative location, a summary table and a local repro
command for the job's main check. Unit and integration jobs parse their
test logs and preserve the original exit code, with the workflow stating
whether the log is verbose (`go test -v`) rather than the reporter
sniffing log text that test output could contain; a reporter crash there
degrades to a warning and never masks the result. The other non-release
jobs report the job, SHA and repro command on failure or cancellation,
without a fabricated exit code. A checkout failure leaves no reporter
script on disk, so that one case still produces no structured report. The coverage job already publishes its own
structured report and `integration-complete` is a single test over shard
results, so both are exempt by explicit name, as are the release jobs; a
guard test fails if any other non-release job is added without the
reporter as its last two steps, so a failure in any later step is still
reported.
