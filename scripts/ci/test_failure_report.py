import json
from pathlib import Path
import tempfile
import unittest

import failure_report


UNIT_LOG = """\
--- FAIL: TestThing (0.01s)
    internal/thing_test.go:42: expected 1, got 2
FAIL
FAIL\tgithub.com/example/pkg\t0.123s
ok  \tgithub.com/example/other\t2.500s
"""

PANIC_LOG = """\
panic: runtime error: index out of range [3] with length 2

goroutine 1 [running]:
github.com/example/pkg.Run()
\t/home/runner/work/pkg/run.go:17 +0x20
FAIL\tgithub.com/example/pkg\t0.010s
"""

TIMEOUT_LOG = "panic: test timed out after 20m0s\n"

BUILD_LOG = """\
# github.com/example/pkg
pkg/thing.go:9:2: undefined: Missing
FAIL\tgithub.com/example/pkg [build failed]
"""


class ParseLogTests(unittest.TestCase):
    def test_unit_failure_has_location_and_slowest(self):
        failures, slowest = failure_report.parse_log(UNIT_LOG)
        self.assertEqual(failures[0]["kind"], "test_failure")
        self.assertEqual(failures[0]["name"], "TestThing")
        self.assertEqual((failures[0]["file"], failures[0]["line"]),
                         ("internal/thing_test.go", 42))
        self.assertEqual(slowest[0], {"package": "github.com/example/other",
                                      "seconds": 2.5})

    def test_panic_location_comes_from_stack(self):
        failures, _ = failure_report.parse_log(
            PANIC_LOG, workspace="/home/runner/work")
        self.assertEqual(failures[0]["kind"], "panic")
        self.assertEqual(failures[0]["line"], 17)

    def test_timeout_is_its_own_kind(self):
        failures, _ = failure_report.parse_log(TIMEOUT_LOG)
        self.assertEqual(failures[0]["kind"], "timeout")
        self.assertIsNone(failures[0]["file"])

    def test_build_error_and_package_failure(self):
        failures, _ = failure_report.parse_log(BUILD_LOG)
        self.assertEqual([f["kind"] for f in failures],
                         ["build_error", "package_failure"])
        self.assertEqual((failures[0]["file"], failures[0]["line"]),
                         ("pkg/thing.go", 9))

    def test_fatal_error_and_empty_and_garbage_logs(self):
        failures, slowest = failure_report.parse_log(
            "fatal error: all goroutines are asleep - deadlock!\n\x00\xff binary\n")
        self.assertEqual(failures[0]["kind"], "panic")
        self.assertEqual(slowest, [])
        self.assertEqual(failure_report.parse_log(""), ([], []))
        self.assertEqual(failure_report.parse_log("all good\n"), ([], []))


class ReportTests(unittest.TestCase):
    def setUp(self):
        import contextlib
        import io
        self.stdout = self.enterContext(contextlib.redirect_stdout(io.StringIO()))
    def test_truncation_is_counted(self):
        log = "".join(f"--- FAIL: Test{i} (0.00s)\n" for i in range(5))
        report = failure_report.build_report("test", "", "abc", "make test",
                                             1, log, 2)
        self.assertEqual(report["failure_count"], 5)
        self.assertEqual(report["annotations_truncated"], 3)
        self.assertEqual(len(report["failures"]), 5)
        self.assertEqual(len(failure_report.annotations(report)), 2)
        self.assertIsNone(report["shard"])
        self.assertIn("3 more failures beyond the annotation cap",
                      failure_report.markdown(report))

    def test_annotation_escaping_and_location(self):
        log = "--- FAIL: TestA (0.00s)\n    pkg/a_test.go:1: 100% bad, really: yes\n"
        report = failure_report.build_report("test", "jobs", "abc",
                                             "make test", 1, log, 20)
        annotation = failure_report.annotations(report)[0]
        self.assertIn("file=pkg/a_test.go,line=1", annotation)
        self.assertIn("100%25 bad", annotation)
        self.assertNotIn("\n", annotation)
        self.assertIn("Failure report: test (jobs)",
                      failure_report.markdown(report))

    def test_no_parsed_failure_still_reports(self):
        report = failure_report.build_report("lint", "", "abc", "make lint",
                                             2, "", 20)
        self.assertIn("exit code 2", failure_report.annotations(report)[0])
        self.assertIn("No structured failure was parsed",
                      failure_report.markdown(report))

    def test_main_writes_json_summary_and_annotations(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            log = root / "unit.log"
            log.write_text(UNIT_LOG, encoding="utf-8")
            output = root / "nested" / "report.json"
            summary = root / "summary.md"
            status = failure_report.main([
                "--job", "test", "--sha", "abc", "--repro", "make test/short",
                "--exit-code", "1", "--log", str(log),
                "--json-output", str(output), "--summary-file", str(summary),
            ])
            self.assertEqual(status, 0)
            report = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(report["schema_version"], 1)
            self.assertEqual(report["exit_code"], 1)
            self.assertIn("Slowest completed packages",
                          summary.read_text(encoding="utf-8"))
            self.assertIn("::error file=internal/thing_test.go,line=42,",
                          self.stdout.getvalue())

    def test_main_verbose_flag(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            log = root / "integration.log"
            log.write_text(
                "=== RUN   TestA\n    internal/a/a_test.go:10: boom\n"
                "--- FAIL: TestA (0s)\n", encoding="utf-8")
            output = root / "report.json"
            status = failure_report.main([
                "--job", "integration", "--verbose", "--sha", "abc",
                "--repro", "make test/integration", "--exit-code", "1",
                "--log", str(log), "--json-output", str(output),
            ])
            self.assertEqual(status, 0)
            report = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(report["failures"][0]["file"],
                             "internal/a/a_test.go")

    def test_main_without_log_or_summary(self):
        with tempfile.TemporaryDirectory() as tmp:
            output = Path(tmp) / "report.json"
            status = failure_report.main([
                "--job", "dashboard", "--sha", "abc", "--repro", "npm test",
                "--exit-code", "1", "--log", str(Path(tmp) / "missing.log"),
                "--json-output", str(output),
            ])
            self.assertEqual(status, 0)
            self.assertEqual(json.loads(output.read_text())["failure_count"], 0)



class EdgeTests(unittest.TestCase):
    def test_absolute_runner_path_relativized_or_dropped(self):
        log = ("panic: boom\n\t/home/runner/work/repo/repo/internal/x.go:17 +0x20\n")
        report = failure_report.build_report(
            "test", "", "abc", "make test", 1, log, 20,
            "/home/runner/work/repo/repo")
        self.assertEqual(report["failures"][0]["file"], "internal/x.go")
        report = failure_report.build_report(
            "test", "", "abc", "make test", 1, log, 20, "")
        self.assertIsNone(report["failures"][0]["file"])
        self.assertIsNone(report["failures"][0]["line"])
        annotation = failure_report.annotations(report)[0]
        self.assertNotIn("file=", annotation)

    def test_location_not_attributed_across_tests(self):
        log = ("=== RUN   TestA\n    a_test.go:10: note\n--- PASS: TestA (0.00s)\n"
               "=== RUN   TestB\n--- FAIL: TestB (0.00s)\n")
        failures, _ = failure_report.parse_log(log, verbose=True)
        self.assertIsNone(failures[0]["file"])

    def test_bare_package_failure_parsed(self):
        failures, _ = failure_report.parse_log("FAIL\tgithub.com/example/pkg\t0.123s\n")
        self.assertEqual(failures[0]["kind"], "package_failure")

    def test_unknown_exit_code_not_fabricated(self):
        report = failure_report.build_report("lint", "", "abc", "make lint",
                                             None, "", 20)
        self.assertIsNone(report["exit_code"])
        self.assertIn("Job failed.", failure_report.annotations(report)[0])
        self.assertIn("Failed at", failure_report.markdown(report))

    def test_positive_validation(self):
        self.assertEqual(failure_report._positive("3"), 3)
        with self.assertRaises(Exception):
            failure_report._positive("0")


class SiblingTests(unittest.TestCase):
    def test_panic_skips_stdlib_frame(self):
        log = ("panic: boom\n\t/usr/local/go/src/runtime/panic.go:1 +0x1\n"
               "\t/home/runner/work/repo/repo/internal/x.go:17 +0x20\n")
        report = failure_report.build_report(
            "test", "", "abc", "make test", 1, log, 10,
            "/home/runner/work/repo/repo")
        self.assertEqual(report["failures"][0]["file"], "internal/x.go")

    def test_dot_relative_location_kept(self):
        self.assertEqual(failure_report._relative("./pkg/x.go", ""), "pkg/x.go")
        self.assertIsNone(failure_report._relative("../x.go", ""))
        self.assertIsNone(failure_report._relative(None, ""))
        self.assertIsNone(failure_report._relative(
            "github.com/example/pkg/x.go", ""))

    def test_basename_location_dropped(self):
        log = "--- FAIL: TestA (0s)\n    thing_test.go:42: boom\n"
        report = failure_report.build_report(
            "test", "", "abc", "make test", 1, log, 10)
        self.assertIsNone(report["failures"][0]["file"])

    def test_excerpt_contains_failure_and_name_capped(self):
        log = ("x" * 1000 + "\n") * 5 + "--- FAIL: TestA (0.00s)\n"
        failures, _ = failure_report.parse_log(log)
        self.assertIn("--- FAIL: TestA", failures[0]["excerpt"])
        failures, _ = failure_report.parse_log("panic: " + "y" * 5000 + "\n")
        self.assertEqual(len(failures[0]["name"]), 500)


class PostPushTests(unittest.TestCase):
    def test_failed_package_without_parsed_failure_kept(self):
        log = ("--- FAIL: TestA (0.00s)\nFAIL\tgithub.com/example/a\t0.1s\n"
               "FAIL\tgithub.com/example/b\t0.2s\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual([f["kind"] for f in failures],
                         ["test_failure", "package_failure"])
        self.assertEqual(failures[1]["name"], "github.com/example/b")

    def test_nonverbose_location_not_from_previous_test(self):
        log = ("--- FAIL: TestA (0.00s)\n    internal/a/a_test.go:10: x\n"
               "--- FAIL: TestB (0.00s)\n    internal/b/b_test.go:20: y\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual(failures[0]["file"], "internal/a/a_test.go")
        self.assertEqual(failures[1]["file"], "internal/b/b_test.go")

    def test_subtest_parent_not_double_counted(self):
        log = ("    --- FAIL: TestA/sub (0.00s)\n--- FAIL: TestA (0.00s)\n"
               "FAIL\tgithub.com/example/a\t0.1s\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual([f["name"] for f in failures], ["TestA/sub"])

    def test_data_race_kind(self):
        failures, _ = failure_report.parse_log("WARNING: DATA RACE\n")
        self.assertEqual(failures[0]["kind"], "data_race")


class AttributionTests(unittest.TestCase):
    def test_long_verbose_test_keeps_own_location(self):
        log = ("=== RUN   TestA\n" + "log line\n" * 35
               + "    internal/a/a_test.go:10: boom\n--- FAIL: TestA (1s)\n"
               "=== RUN   TestB\n    internal/b/b_test.go:20: boom\n"
               "--- FAIL: TestB (1s)\n")
        failures, _ = failure_report.parse_log(log, verbose=True)
        self.assertEqual(failures[0]["file"], "internal/a/a_test.go")
        self.assertEqual(failures[1]["file"], "internal/b/b_test.go")

    def test_parallel_silent_fail_not_attributed_to_passed_test(self):
        log = ("=== RUN   TestA\n=== RUN   TestB\n=== CONT  TestB\n"
               "    x_test.go:4: script output:\n"
               "        internal/b/b.go:20: something\n"
               "--- PASS: TestB (0.00s)\n--- FAIL: TestA (0.05s)\n")
        failures, _ = failure_report.parse_log(log, verbose=True)
        self.assertIsNone(failures[0]["file"])

    def test_indented_subtest_result_is_boundary(self):
        for result in ("PASS", "SKIP"):
            log = ("=== RUN   TestParent\n=== RUN   TestParent/sub\n"
                   "    x_test.go:4: out\n"
                   "        internal/b/b.go:20: something\n"
                   f"    --- {result}: TestParent/sub (0.00s)\n"
                   "--- FAIL: TestParent (0.05s)\n")
            failures, _ = failure_report.parse_log(log, verbose=True)
            self.assertIsNone(failures[0]["file"], result)

    def test_panic_scan_stops_at_package_boundary(self):
        log = ("panic: boom\n\t/usr/local/go/src/runtime/panic.go:1 +0x1\n"
               "FAIL\tpkg1\t0.1s\n=== RUN   TestB\n"
               "    internal/b/b_test.go:20: y\n--- FAIL: TestB (0s)\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual(failures[0]["kind"], "panic")
        self.assertIsNone(failures[0]["file"])

    def test_timeout_has_no_misattributed_location(self):
        log = ("panic: test timed out after 20m0s\n"
               "\t/home/runner/work/repo/repo/internal/jobs/x_test.go:41 +0x1\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual(failures[0]["kind"], "timeout")
        self.assertIsNone(failures[0]["file"])

    def test_first_race_does_not_take_second_race_location(self):
        log = ("WARNING: DATA RACE\n"
               "\t/home/runner/go/pkg/mod/dep/x.go:1 +0x1\n"
               "==================\nWARNING: DATA RACE\n"
               "\t/home/runner/work/repo/repo/internal/b/b.go:20 +0x1\n"
               "==================\n")
        failures, _ = failure_report.parse_log(
            log, workspace="/home/runner/work/repo/repo")
        self.assertIsNone(failures[0]["file"])
        self.assertEqual(failures[1]["file"], "internal/b/b.go")

    def test_test_failure_scan_stops_at_race_and_panic_reports(self):
        verbose = ("=== RUN   TestA\n    internal/a/a_test.go:10: boom\n"
                   "==================\nWARNING: DATA RACE\n"
                   "    /home/runner/work/repo/repo/internal/b/b.go:20 +0x1\n"
                   "==================\n--- FAIL: TestA (0.00s)\n")
        failures, _ = failure_report.parse_log(verbose, verbose=True)
        test_failure = [f for f in failures if f["kind"] == "test_failure"][0]
        self.assertIsNone(test_failure["file"])
        nonverbose = ("--- FAIL: TestA (0.00s)\npanic: boom\n"
                      "    /home/runner/work/repo/repo/internal/b/b.go:20 +0x1\n")
        failures, _ = failure_report.parse_log(nonverbose)
        test_failure = [f for f in failures if f["kind"] == "test_failure"][0]
        self.assertIsNone(test_failure["file"])

    def test_verbose_failure_without_run_boundary(self):
        log = "--- FAIL: TestA (0s)\n=== RUN   TestB\n"
        failures, _ = failure_report.parse_log(log, verbose=True)
        self.assertIsNone(failures[0]["file"])

    def test_same_parent_name_other_package_kept(self):
        log = ("    --- FAIL: TestA/sub (0s)\n--- FAIL: TestA (0s)\n"
               "FAIL\tpkg1\t0.1s\n--- FAIL: TestA (0s)\nFAIL\tpkg2\t0.1s\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual([f["name"] for f in failures],
                         ["TestA/sub", "TestA"])

    def test_silent_package_after_build_failure_kept(self):
        log = ("# pkg1\npkg1/x.go:1: undefined\nFAIL\tpkg1 [build failed]\n"
               "FAIL\tpkg2\t0.2s\n")
        failures, _ = failure_report.parse_log(log)
        self.assertIn("pkg2", [f["name"] for f in failures])


class ReviewFixTests(unittest.TestCase):
    def test_run_text_in_output_does_not_flip_attribution(self):
        log = ("--- FAIL: TestA (0s)\n    internal/a/a_test.go:10: x\n"
               "--- FAIL: TestB (0s)\n    internal/b/b_test.go:20: y\n"
               "=== RUN   TestFake\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual(failures[0]["file"], "internal/a/a_test.go")
        self.assertEqual(failures[1]["file"], "internal/b/b_test.go")

    def test_module_and_parenthesized_locations(self):
        log = ("--- FAIL: TestA (0s)\n"
               "    github.com/hitesh22rana/chronoverse/internal/a/a_test.go:10: x\n"
               "--- FAIL: TestB (0s)\n"
               "    (internal/b/b_test.go:20) y\n")
        report = failure_report.build_report(
            "test", "", "abc", "make test", 1, log, 10)
        self.assertIsNone(report["failures"][0]["file"])
        self.assertEqual(report["failures"][1]["file"],
                         "internal/b/b_test.go")

    def test_many_subtest_failures_dedupe_fast(self):
        import time
        log = "".join(
            f"    --- FAIL: TestA/sub{i} (0s)\n" for i in range(5000))
        log += "--- FAIL: TestA (0s)\nFAIL\tpkg\t0.1s\n"
        started = time.monotonic()
        failures, _ = failure_report.parse_log(log)
        self.assertLess(time.monotonic() - started, 2.0)
        self.assertEqual(len(failures), 5000)


class BoundaryTests(unittest.TestCase):
    def test_cached_package_is_boundary_for_silent_failure(self):
        log = ("--- FAIL: TestA (0s)\nok  \tpkg1\t(cached)\n"
               "?   \tpkg2\t[no test files]\nFAIL\tpkg3\t0.2s\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual([f["kind"] for f in failures],
                         ["test_failure", "package_failure"])
        self.assertEqual(failures[1]["name"], "pkg3")

    def test_verbose_scan_stops_at_cached_boundary(self):
        log = ("    internal/a/a_test.go:10: x\nok  \tpkg1\t(cached)\n"
               "--- FAIL: TestB (0s)\n")
        failures, _ = failure_report.parse_log(log, verbose=True)
        self.assertIsNone(failures[0]["file"])


class SettleUpTests(unittest.TestCase):
    def test_silent_then_attributed_package_no_duplicate(self):
        log = ("FAIL\tpkg1\t0.1s\nok  \tpkg2\t0.1s\n"
               "--- FAIL: TestB (0s)\nFAIL\tpkg3\t0.1s\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual([(f["kind"], f["name"]) for f in failures],
                         [("package_failure", "pkg1"),
                          ("test_failure", "TestB")])

    def test_cached_coverage_suffix_is_boundary(self):
        log = ("--- FAIL: TestA (0s)\n"
               "ok  \tpkg1\t(cached)\tcoverage: 80.0% of statements\n"
               "FAIL\tpkg3\t0.2s\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual([f["kind"] for f in failures],
                         ["test_failure", "package_failure"])
        verbose = ("    internal/a/a_test.go:10: x\n"
                   "ok  \tpkg1\t(cached)\tcoverage: 80.0% of statements\n"
                   "--- FAIL: TestB (0s)\n")
        failures, _ = failure_report.parse_log(verbose, verbose=True)
        self.assertIsNone(failures[0]["file"])

    def test_scan_continues_past_unannotatable_frame(self):
        log = ("panic: boom\n"
               "\tgithub.com/example/dep/x.go:1 +0x1\n"
               "\t/home/runner/work/repo/repo/internal/b/b.go:20 +0x1\n")
        report = failure_report.build_report(
            "test", "", "abc", "make test", 1, log, 10,
            "/home/runner/work/repo/repo")
        self.assertEqual(report["failures"][0]["file"], "internal/b/b.go")


class PredicateTests(unittest.TestCase):
    def test_workspace_without_work_segment(self):
        log = ("--- FAIL: TestA (0s)\n"
               "    /github/workspace/internal/a/a_test.go:10: x\n")
        report = failure_report.build_report(
            "test", "", "abc", "make test", 1, log, 10, "/github/workspace")
        self.assertEqual(report["failures"][0]["file"],
                         "internal/a/a_test.go")

    def test_dot_relative_location(self):
        log = "--- FAIL: TestA (0s)\n    ./internal/a/a_test.go:10: x\n"
        failures, _ = failure_report.parse_log(log)
        self.assertEqual(failures[0]["file"], "internal/a/a_test.go")
        log = ("panic: boom\n\t./internal/b/b.go:20 +0x1\n"
               "\t/home/runner/work/repo/repo/internal/c/c.go:30 +0x1\n")
        failures, _ = failure_report.parse_log(
            log, workspace="/home/runner/work/repo/repo")
        self.assertEqual(failures[0]["file"], "internal/c/c.go")

    def test_other_checkout_frame_skipped(self):
        log = ("panic: boom\n"
               "\t/home/runner/work/other/other/internal/x.go:1 +0x1\n"
               "\t/home/runner/work/repo/repo/internal/b/b.go:20 +0x1\n")
        failures, _ = failure_report.parse_log(
            log, workspace="/home/runner/work/repo/repo")
        self.assertEqual(failures[0]["file"], "internal/b/b.go")

    def test_relative_stdlib_frame_not_annotated(self):
        log = ("panic: boom\n\ttesting/testing.go:1792 +0x1\n"
               "\truntime/panic.go:123 +0x1\n")
        failures, _ = failure_report.parse_log(
            log, workspace="/home/runner/work/repo/repo")
        self.assertIsNone(failures[0]["file"])

    def test_second_candidate_on_line(self):
        log = ("--- FAIL: TestA (0s)\n"
               "    github.com/dep/x.go:1 and internal/b/b.go:20\n"
               "--- FAIL: TestB (0s)\n"
               "    thing_test.go:42: see internal/c/c.go:30\n")
        failures, _ = failure_report.parse_log(log)
        self.assertEqual(failures[0]["file"], "internal/b/b.go")
        self.assertEqual(failures[1]["file"], "internal/c/c.go")


class DottedWorkspaceTests(unittest.TestCase):
    def test_dotted_top_level_directory_proven_by_workspace(self):
        log = ("panic: boom\n"
               "\t/home/runner/work/repo/repo/v1.2/b.go:20 +0x1\n"
               "\t/home/runner/work/repo/repo/internal/c/c.go:30 +0x1\n")
        failures, _ = failure_report.parse_log(
            log, workspace="/home/runner/work/repo/repo")
        self.assertEqual(failures[0]["file"], "v1.2/b.go")
        report = failure_report.build_report(
            "test", "", "abc", "make test", 1, log, 10, "/home/runner/work/repo/repo")
        self.assertEqual(report["failures"][0]["file"], "v1.2/b.go")

    def test_parallel_owner(self):
        for marker in ("RUN", "CONT", "NAME"):
            log = (f"=== {marker}  TestB\n    b_test.go:7: internal/b/b.go:99\n"
                   "--- FAIL: TestA (0s)\n--- PASS: TestB (0s)\n")
            failures, _ = failure_report.parse_log(log, verbose=True)
            self.assertIsNone(failures[0]["file"])

    def test_invalid_locations(self):
        for path in ("a/../../b.go:3", "internal/x.go:0", "runtime/panic.go:9",
                     "internal/x.go:123456789012345", "thing.go:2"):
            for log in (f"--- FAIL: TestA (0s)\n    {path}: err", f"{path}: err"):
                failures, _ = failure_report.parse_log(log)
                self.assertIsNone(failures[0]["file"])

    def test_summary_cells(self):
        log = "panic: ![a](https://example.org/log)\nok\t<b>\t1.0s\n"
        report = failure_report.build_report("test", "", "a", "make test", 1, log, 10)
        summary = failure_report.markdown(report)
        self.assertNotIn("![", summary)
        self.assertNotIn("<b>", summary)




class NativeReviewSiblingTests(unittest.TestCase):
    def test_unwritable_summary_still_annotates(self):
        import contextlib
        import io
        with tempfile.TemporaryDirectory() as tmp, \
                contextlib.redirect_stdout(io.StringIO()) as stdout:
            output = Path(tmp) / "failure.json"
            status = failure_report.main([
                "--job", "test", "--sha", "abc", "--repro", "make test",
                "--exit-code", "1", "--json-output", str(output),
                "--summary-file", str(Path(tmp) / "missing" / "s.md")])
            self.assertEqual(status, 0)
            self.assertIn("Could not write the job summary", stdout.getvalue())
            self.assertIn("::error", stdout.getvalue())

    def test_markdown_header_fields_are_encoded(self):
        report = failure_report.build_report(
            "a|b", "![x](y)", "s`h", "make `x`", 1, "", 10)
        text = failure_report.markdown(report)
        self.assertNotIn("![x]", text)
        self.assertNotIn("a|b", text)

    def test_repro_and_sha_render_as_html_code(self):
        # Entities inside a markdown code span render literally, so the
        # summary must use HTML code for the encoded command to read as
        # the command. Every workflow repro carries an encoded
        # character: a slash, or && and a colon for the JS jobs.
        for repro, encoded in (
                ("make test/short", "make test&#47;short"),
                ("cd dashboard && npm run test:coverage",
                 "cd dashboard &#38;&#38; npm run test&#58;coverage"),
                ("cd static && npm run check",
                 "cd static &#38;&#38; npm run check")):
            with self.subTest(repro=repro):
                report = failure_report.build_report(
                    "test", "", "abc`def", repro, 1, "", 10)
                text = failure_report.markdown(report)
                self.assertIn(f"<code>{encoded}</code>", text)
                self.assertIn("<code>abc&#96;def</code>", text)
                self.assertNotIn("`", text)

    def test_summary_fields_do_not_render_emphasis(self):
        log = ("panic: __bold__\n"
               "ok\tgithub.com/example/b_c\t1.0s\n")
        report = failure_report.build_report(
            "__job__", "__shard__", "abc", "make test", 1, log, 10)
        text = failure_report.markdown(report)
        self.assertNotIn("__", text)
        self.assertIn("&#95;&#95;bold&#95;&#95;", text)


if __name__ == "__main__":
    unittest.main()
