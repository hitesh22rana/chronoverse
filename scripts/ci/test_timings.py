import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import timings


def run(run_id, conclusion="success", attempt=1, status="completed",
        wall=600, queue=10):
    return {
        "id": run_id,
        "status": status,
        "conclusion": conclusion,
        "run_attempt": attempt,
        "created_at": "2027-01-01T00:00:00Z",
        "run_started_at": f"2027-01-01T00:00:{queue:02d}Z",
        "updated_at": "2027-01-01T00:10:10Z" if wall == 600
        else "2027-01-01T00:01:10Z",
        "jobs": [{
            "name": "test",
            "created_at": "2027-01-01T00:00:10Z",
            "started_at": "2027-01-01T00:00:20Z",
            "completed_at": "2027-01-01T00:05:20Z",
            "steps": [
                {"name": "Check out code",
                 "started_at": "2027-01-01T00:00:20Z",
                 "completed_at": "2027-01-01T00:00:30Z"},
                {"name": "Setup Go Environment",
                 "started_at": "2027-01-01T00:00:30Z",
                 "completed_at": "2027-01-01T00:01:30Z"},
                {"name": "Restore cache",
                 "started_at": "2027-01-01T00:01:30Z",
                 "completed_at": "2027-01-01T00:01:40Z"},
                {"name": "Build code",
                 "started_at": "2027-01-01T00:01:40Z",
                 "completed_at": "2027-01-01T00:02:40Z"},
                {"name": "Run tests",
                 "started_at": "2027-01-01T00:02:40Z",
                 "completed_at": "2027-01-01T00:05:20Z"},
                {"name": "Mystery", "conclusion": "skipped", "started_at": None, "completed_at": None},
            ],
        }],
    }


class PercentileTests(unittest.TestCase):
    def test_nearest_rank(self):
        values = [float(i) for i in range(1, 101)]
        self.assertEqual(timings.percentile(values, 50), 50)
        self.assertEqual(timings.percentile(values, 95), 95)
        self.assertEqual(timings.percentile([7.0], 95), 7)
        self.assertIsNone(timings.percentile([], 50))

    def test_duration_edges(self):
        self.assertIsNone(timings.duration(None, "2027-01-01T00:00:00Z"))
        self.assertIsNone(timings.duration("2027-01-01T00:00:00Z", None))
        self.assertIsNone(timings.duration("2027-01-01T00:01:00Z",
                                           "2027-01-01T00:00:00Z"))

    def test_retry_after_on_service_unavailable(self):
        for value, seconds in [("12", 12), ("Fri, 01 Jan 2100 00:00:00 GMT", 60),
                               ("bad", 1)]:
            error = timings.urllib.error.HTTPError(
                "https://example.test", 503, "busy", {"Retry-After": value}, None)
            self.assertEqual(timings._retry_delay(error), seconds)

    def test_budget_boundary(self):
        self.assertEqual(timings.stats(list(range(1, 11))),
                         {"n": 10, "p50": 5, "p95": 10})
        runs = [run(i) for i in range(1, 11)]
        runs[-1]["updated_at"] = runs[-1]["created_at"]
        self.assertEqual(timings.budget_warnings(timings.summarize(runs), 1, 2), [])

    def test_job_name_stays_in_one_cell(self):
        sample = run(1)
        sample["jobs"][0]["name"] = "a\n::warning::fake|<b>"
        md = timings.markdown(timings.summarize([sample]), [])
        self.assertNotIn("\n::warning", md)
        self.assertNotIn("<b>", md)
        sample["jobs"][0]["name"] = "__bold__"
        md = timings.markdown(timings.summarize([sample]), [])
        self.assertNotIn("__bold__", md)
        self.assertIn("&#95;&#95;bold&#95;&#95;", md)

    def test_incomplete_bucket(self):
        sample = run(1)
        step = sample["jobs"][0]["steps"][-1]
        step["completed_at"] = None
        for conclusion, n in [("success", 0), ("skipped", 1)]:
            step["conclusion"] = conclusion
            passing = timings.summarize([sample])["groups"]["passing"]
            self.assertEqual(passing["step_runner_seconds"]["test"]["n"], n)
            self.assertEqual(passing["jobs"]["test"]["execution_seconds"]["n"], 1)

    def test_classify_step(self):
        self.assertEqual(timings.classify_step("Check out code"), "checkout")
        self.assertEqual(timings.classify_step("Save cache"), "cache")
        self.assertEqual(timings.classify_step("Install dependencies"), "setup")
        self.assertEqual(timings.classify_step("Build"), "build")
        self.assertEqual(timings.classify_step("Run linters"), "test")
        self.assertEqual(timings.classify_step("Mystery"), "other")


class SummarizeTests(unittest.TestCase):
    def test_groups_drops_and_buckets(self):
        runs = [
            run(1), run(2, wall=60),
            run(3, conclusion="failure", wall=60),
            run(4, conclusion="timed_out", wall=60),
            run(5, attempt=2),
            run(6, status="in_progress", conclusion=None),
            run(7, conclusion="cancelled"),
            run(8, conclusion="skipped"),
        ]
        report = timings.summarize(runs)
        self.assertEqual(report["runs_considered"], 8)
        self.assertEqual(report["dropped"],
                         {"rerun": 1, "unfinished": 1, "cancelled": 1,
                          "other": 1})
        passing = report["groups"]["passing"]
        self.assertEqual(passing["runs"], 2)
        self.assertEqual(passing["wall_seconds"]["p50"], 60)
        self.assertEqual(passing["wall_seconds"]["p95"], 600)
        self.assertEqual(passing["queue_seconds"]["p50"], 10)
        self.assertEqual(passing["jobs"]["test"]["execution_seconds"]["p50"], 300)
        self.assertEqual(passing["jobs"]["test"]["wait_seconds"]["p50"], 10)
        self.assertEqual(passing["step_runner_seconds"]["test"]["p50"], 160)
        self.assertEqual(report["groups"]["failing"]["runs"], 2)
        text = timings.markdown(report, [])
        self.assertIn("Passing runs (2)", text)
        self.assertIn("| test | 2 | 300s | 300s | 2 | 10s | 10s |", text)
        self.assertEqual(report["sample_created_at"]["earliest"],
                         "2027-01-01T00:00:00Z")

    def test_empty_and_budget_warnings(self):
        report = timings.summarize([])
        self.assertEqual(timings.budget_warnings(report, 450, 700), [])
        self.assertIn("n/a", timings.markdown(report, []))
        report = timings.summarize([run(1)] * 10)
        warnings = timings.budget_warnings(report, 450, 500)
        self.assertEqual(len(warnings), 2)
        self.assertIn("Warning:", timings.markdown(report, warnings))
        self.assertEqual(timings.budget_warnings(report, 700, 700), [])
        # No budget warning on a tiny sample.
        small = timings.summarize([run(1)])
        self.assertEqual(timings.budget_warnings(small, 1, 1), [])


class FetchTests(unittest.TestCase):
    def test_fetch_runs_paginates_and_attaches_jobs(self):
        pages = [
            {"total_count": 3, "workflow_runs": [run(1), run(2)]},
            {"total_count": 3, "workflow_runs": [run(3)]},
            {"total_count": 1, "jobs": [{"id": 11, "name": "test"}]},
            {"total_count": 0, "jobs": []},
            {"total_count": 0, "jobs": []},
        ]
        with mock.patch.object(timings, "get_json",
                               side_effect=pages) as get:
            runs = timings.fetch_runs("owner/repo", "ci.yaml", 3, "token")
        self.assertEqual([r["id"] for r in runs], [1, 2, 3])
        self.assertEqual(runs[0]["jobs"], [{"id": 11, "name": "test"}])
        self.assertIn("page=2", get.call_args_list[1].args[0])
        self.assertIn("/attempts/1/jobs?", get.call_args_list[2].args[0])

    def test_incomplete_pages(self):
        first = {"total_count": 2, "workflow_runs": [run(1)]}
        one = {"total_count": 1, "workflow_runs": [run(1)]}
        jobs = {"total_count": 2, "jobs": [{"id": 7}]}
        for pages in (
            [{}], [first, first, dict(first, workflow_runs=[])], [first, dict(first, workflow_runs=[])],
            [dict(one, total_count=0)], [dict(one, total_count=-1)],
            [dict(one, workflow_runs=[run(0)])],
            [dict(one, workflow_runs=[run(1, status="")])],
            [one, {}], [one, jobs, jobs], [one, jobs, dict(jobs, jobs=[])],
        ):
            with self.subTest(pages=pages), mock.patch.object(
                    timings, "get_json", side_effect=pages), \
                    self.assertRaises((ValueError, KeyError)):
                timings.fetch_runs("o/r", "ci.yaml", 150, "")

    def test_fetch_runs_stops_on_empty_page(self):
        with mock.patch.object(timings, "get_json",
                               return_value={"total_count": 0, "workflow_runs": []}):
            self.assertEqual(timings.fetch_runs("o/r", "ci.yaml", 150, ""), [])

    def test_get_json_headers(self):
        response = mock.MagicMock()
        response.__enter__.return_value.read.return_value = b'{"ok": true}'
        with mock.patch.object(timings.urllib.request, "urlopen",
                               return_value=response) as urlopen:
            self.assertEqual(timings.get_json("https://example.test", "secret"),
                             {"ok": True})
        request = urlopen.call_args.args[0]
        self.assertEqual(request.headers["Authorization"], "Bearer secret")

    def test_main_writes_report_and_warns(self):
        with tempfile.TemporaryDirectory() as tmp:
            output = Path(tmp) / "nested" / "timings.json"
            summary = Path(tmp) / "summary.md"
            with mock.patch.object(timings, "fetch_runs",
                                   return_value=[run(1)]), \
                    mock.patch.dict("os.environ", {"GH_TOKEN": "token"}):
                status = timings.main([
                    "--repo", "owner/repo", "--json-output", str(output),
                    "--summary-file", str(summary),
                    "--budget-p50", "1", "--budget-p95", "2",
                ])
            self.assertEqual(status, 0)
            report = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(report["groups"]["passing"]["runs"], 1)
            self.assertIn("generated_at", report)
            self.assertEqual(report["budget_seconds"],
                             {"p50": 1.0, "p95": 2.0})
            self.assertEqual(report["budget_warnings"], [])
            self.assertIn("CI timings", summary.read_text(encoding="utf-8"))



class MissingTimestampTests(unittest.TestCase):
    def test_missing_timestamps_do_not_crash_or_vanish(self):
        sparse = run(9)
        sparse["run_started_at"] = None
        sparse["jobs"][0]["created_at"] = None
        sparse["jobs"][0]["steps"] = None
        report = timings.summarize([sparse])
        passing = report["groups"]["passing"]
        self.assertEqual(passing["runs"], 1)
        self.assertEqual(passing["wall_seconds"]["n"], 0)
        self.assertEqual(passing["jobs"]["test"]["wait_seconds"]["n"], 0)

    def test_job_without_execution_timestamps(self):
        sparse = run(10)
        sparse["jobs"][0]["started_at"] = None
        sparse["jobs"][0]["completed_at"] = None
        report = timings.summarize([sparse])
        self.assertEqual(report["groups"]["passing"]["jobs"], {})

    def test_get_json_without_token_and_retry(self):
        response = mock.MagicMock()
        response.__enter__.return_value.read.return_value = b'{"ok": true}'
        with mock.patch.object(timings.urllib.request, "urlopen",
                               side_effect=[timings.urllib.error.URLError("x"),
                                            response]) as urlopen:
            self.assertEqual(timings.get_json("https://example.test", ""),
                             {"ok": True})
        self.assertNotIn("Authorization", urlopen.call_args.args[0].headers)

    def test_main_without_summary(self):
        with tempfile.TemporaryDirectory() as tmp:
            output = Path(tmp) / "timings.json"
            with mock.patch.object(timings, "fetch_runs", return_value=[]):
                status = timings.main(["--repo", "o/r",
                                       "--json-output", str(output)])
            self.assertEqual(status, 0)

    def test_positive_validation(self):
        self.assertEqual(timings._positive("2"), 2)
        with self.assertRaises(Exception):
            timings._positive("-1")

    def test_fetch_stops_at_limit(self):
        pages = [{"total_count": 5, "workflow_runs": [run(1), run(2)]},
                 {"total_count": 0, "jobs": []}, {"total_count": 0, "jobs": []}]
        with mock.patch.object(timings, "get_json", side_effect=pages):
            runs = timings.fetch_runs("o/r", "ci.yaml", 2, "")
        self.assertEqual(len(runs), 2)

    def test_fetch_skips_dropped_runs_jobs(self):
        pages = [{"total_count": 2, "workflow_runs": [
            run(1), run(2, conclusion="cancelled")]},
            {"total_count": 0, "jobs": []}]
        with mock.patch.object(timings, "get_json", side_effect=pages) as get:
            runs = timings.fetch_runs("o/r", "ci.yaml", 2, "")
        self.assertEqual(get.call_count, 2)
        self.assertEqual(runs[1]["jobs"], [])



class PaginationAndWarningTests(unittest.TestCase):
    def test_jobs_paginate_past_100(self):
        pages = [{"total_count": 1, "workflow_runs": [run(1)]},
                 {"total_count": 101, "jobs": [
                     {"id": i + 1, "name": f"job-{i}"} for i in range(100)]},
                 {"total_count": 101, "jobs": [{"id": 101, "name": "last"}]}]
        with mock.patch.object(timings, "get_json", side_effect=pages):
            runs = timings.fetch_runs("o/r", "ci.yaml", 1, "")
        self.assertEqual(len(runs[0]["jobs"]), 101)

    def test_main_prints_budget_warnings(self):
        import contextlib
        import io
        with tempfile.TemporaryDirectory() as tmp, \
                contextlib.redirect_stdout(io.StringIO()) as stdout:
            output = Path(tmp) / "timings.json"
            with mock.patch.object(timings, "fetch_runs",
                                   return_value=[run(i) for i in range(10)]):
                status = timings.main([
                    "--repo", "o/r", "--json-output", str(output),
                    "--budget-p50", "1", "--budget-p95", "2"])
            self.assertEqual(status, 0)
            warnings = json.loads(output.read_text())["budget_warnings"]
            self.assertEqual(len(warnings), 2)
            for warning in warnings:
                self.assertIn(f"::warning title=CI timing budget::{warning}",
                              stdout.getvalue())

class SiblingTests(unittest.TestCase):
    def test_skipped_and_cancelled_jobs_excluded(self):
        sparse = run(11)
        sparse["jobs"].append({"name": "release-x", "conclusion": "skipped",
                               "created_at": "2027-01-01T00:00:10Z",
                               "started_at": "2027-01-01T00:00:10Z",
                               "completed_at": "2027-01-01T00:00:10Z",
                               "steps": []})
        report = timings.summarize([sparse])
        self.assertNotIn("release-x", report["groups"]["passing"]["jobs"])

    def test_wait_only_job_present_and_no_fabricated_buckets(self):
        sparse = run(12)
        sparse["jobs"][0]["completed_at"] = None
        sparse["jobs"][0]["steps"] = []
        report = timings.summarize([sparse])
        passing = report["groups"]["passing"]
        self.assertEqual(passing["jobs"]["test"]["wait_seconds"]["n"], 1)
        self.assertEqual(passing["jobs"]["test"]["execution_seconds"]["n"], 0)
        self.assertEqual(passing["step_runner_seconds"]["test"]["n"], 0)

    def test_malformed_and_naive_timestamps(self):
        self.assertIsNone(timings.parse_time("not-a-time"))
        self.assertIsNotNone(timings.parse_time("2027-01-01T00:00:00"))
        self.assertEqual(timings.classify_step(
            "Summarize integration package runtimes"), "other")
        self.assertEqual(timings.classify_step("Use latest tools"), "other")

    def test_budget_validation(self):
        self.assertEqual(timings._budget("10"), 10)
        for bad in ("nan", "inf", "-1", "0"):
            with self.assertRaises(Exception):
                timings._budget(bad)

    def test_http_error_not_retried(self):
        error = timings.urllib.error.HTTPError(
            "https://example.test", 403, "rate", {}, None)
        with mock.patch.object(timings.urllib.request, "urlopen",
                               side_effect=error) as urlopen:
            with self.assertRaises(timings.urllib.error.HTTPError):
                timings.get_json("https://example.test", "")
        self.assertEqual(urlopen.call_count, 1)


class RetryTests(unittest.TestCase):
    def test_5xx_retried_4xx_not(self):
        response = mock.MagicMock()
        response.__enter__.return_value.read.return_value = b'{"ok": true}'
        error = timings.urllib.error.HTTPError(
            "https://example.test", 502, "bad gateway", {}, None)
        with mock.patch.object(timings.urllib.request, "urlopen",
                               side_effect=[error, response]) as urlopen:
            self.assertEqual(timings.get_json("https://example.test", ""),
                             {"ok": True})
        self.assertEqual(urlopen.call_count, 2)

    def test_read_reset_retried_and_classify_tools(self):
        response = mock.MagicMock()
        response.__enter__.return_value.read.return_value = b'{"ok": true}'
        with mock.patch.object(timings.urllib.request, "urlopen",
                               side_effect=[ConnectionResetError(), response]):
            self.assertEqual(timings.get_json("https://example.test", ""),
                             {"ok": True})
        self.assertEqual(timings.classify_step("Restore tools directory"),
                         "cache")
        self.assertEqual(timings.classify_step("Validate inputs"), "setup")


class RateLimitTests(unittest.TestCase):
    def _error(self, code, headers):
        return timings.urllib.error.HTTPError(
            "https://example.test", code, "x", headers, None)

    def test_rate_limit_retried_honoring_retry_after(self):
        response = mock.MagicMock()
        response.__enter__.return_value.read.return_value = b'{"ok": true}'
        for error in (self._error(429, {"Retry-After": "5"}),
                      self._error(403, {"X-RateLimit-Remaining": "0"}),
                      self._error(403, {"Retry-After": "bogus"}),
                      self._error(429, {})):
            with mock.patch.object(timings.urllib.request, "urlopen",
                                   side_effect=[error, response]), \
                    mock.patch.object(timings.time, "sleep") as sleep:
                self.assertEqual(
                    timings.get_json("https://example.test", ""),
                    {"ok": True})
            sleep.assert_called_once()

    def test_retry_after_capped(self):
        self.assertEqual(
            timings._retry_delay(self._error(429, {"Retry-After": "9999"})),
            60.0)
        self.assertIsNone(timings._retry_delay(self._error(404, {})))




class NativeReviewSiblingTests(unittest.TestCase):
    def test_shifted_duplicate_run_is_deduped(self):
        pages = [
            {"total_count": 3, "workflow_runs": [run(3), run(2)]},
            {"total_count": 4, "workflow_runs": [run(2), run(1)]},
            {"total_count": 0, "jobs": []},
            {"total_count": 0, "jobs": []},
            {"total_count": 0, "jobs": []},
        ]
        with mock.patch.object(timings, "get_json", side_effect=pages):
            runs = timings.fetch_runs("o/r", "ci.yaml", 3, "")
        self.assertEqual([r["id"] for r in runs], [3, 2, 1])

    def test_cancelled_and_nameless_steps_mark_bucket_incomplete(self):
        sample = run(1)
        cancelled = dict(sample["jobs"][0], conclusion="cancelled")
        sample["jobs"].append(cancelled)
        passing = timings.summarize([sample])["groups"]["passing"]
        self.assertEqual(passing["step_runner_seconds"]["test"]["n"], 0)
        sample = run(2)
        sample["jobs"][0]["steps"][0].pop("name")
        passing = timings.summarize([sample])["groups"]["passing"]
        self.assertEqual(passing["step_runner_seconds"]["test"]["n"], 0)

    def test_unwritable_summary_still_prints(self):
        import contextlib
        import io
        with tempfile.TemporaryDirectory() as tmp, \
                contextlib.redirect_stdout(io.StringIO()) as stdout:
            output = Path(tmp) / "timings.json"
            with mock.patch.object(timings, "fetch_runs", return_value=[]):
                status = timings.main([
                    "--repo", "o/r", "--json-output", str(output),
                    "--summary-file", str(Path(tmp) / "missing" / "s.md")])
            self.assertEqual(status, 0)
            self.assertIn("Could not write the job summary", stdout.getvalue())
            self.assertTrue(output.exists())




class PagesBranchTests(unittest.TestCase):
    def test_limit_truncates_mid_batch_and_duplicate_jobs_rejected(self):
        pages = [{"total_count": 5, "workflow_runs": [run(1), run(2), run(3)]},
                 {"total_count": 0, "jobs": []},
                 {"total_count": 0, "jobs": []}]
        with mock.patch.object(timings, "get_json", side_effect=pages):
            self.assertEqual(len(timings.fetch_runs("o/r", "ci.yaml", 2, "")), 2)
        pages = [{"total_count": 1, "workflow_runs": [run(1)]},
                 {"total_count": 2, "jobs": [{"id": 7}, {"id": 7}]}]
        with mock.patch.object(timings, "get_json", side_effect=pages), \
                self.assertRaises(ValueError):
            timings.fetch_runs("o/r", "ci.yaml", 1, "")


if __name__ == "__main__":
    unittest.main()
