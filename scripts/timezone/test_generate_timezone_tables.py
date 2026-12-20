#!/usr/bin/env python3
"""Tests for generate_timezone_tables: profile parsing and derivation.

Run: python3 -m unittest discover -s scripts/timezone -t scripts/timezone
"""

from __future__ import annotations

import json
import runpy
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import generate_timezone_tables as gen


def write_profile(root: Path, files: dict[str, str], version: str = "2026e") -> Path:
    root.mkdir(parents=True, exist_ok=True)
    (root / "version").write_text(version + "\n", encoding="utf-8")
    for name in gen.PROFILE_FILES:
        (root / name).write_text(files.get(name, ""), encoding="utf-8")
    return root


BASE_FILES = {
    # Comment, blank, Rule and Zone-continuation lines are part of every
    # real profile file and must be skipped, not parsed as zones/links.
    "africa": (
        "# Africa\n"
        "\n"
        "Rule\tGhana\t1942\tonly\t-\tSep\t1\t0:20\t0:20\tGHST\n"
        "Zone\tAfrica/Abidjan\t-0:16:08\t-\tLMT\t1912\n"
        "\t\t\t0\t-\tGMT\n"
    ),
    "etcetera": "Zone\tEtc/UTC\t0\t-\tUTC\nZone\tEtc/GMT\t0\t-\tGMT\nLink\tEtc/GMT\tGMT\n",
    "backward": "Link\tAfrica/Abidjan\tAfrica/Accra\nLink\tEtc/UTC\tUTC\n",
    "factory": "Zone\tFactory\t0\t-\t-00\n",
}


class GenerateTimezoneTablesTest(unittest.TestCase):
    def generate(self, files: dict[str, str], version: str = "2026e") -> tuple[str, str, str]:
        with tempfile.TemporaryDirectory() as tmp:
            return gen.generate(write_profile(Path(tmp), files, version))

    def test_merged_name_is_alias_not_canonical(self) -> None:
        manifest, go_table, go_canonical = self.generate(BASE_FILES)
        parsed = json.loads(manifest)
        self.assertEqual(parsed["version"], "2026e")
        self.assertEqual(parsed["canonical"], ["Africa/Abidjan", "UTC"])
        self.assertEqual(
            parsed["aliases"],
            [["Africa/Accra", "Africa/Abidjan"], ["Etc/GMT", "UTC"], ["Etc/UTC", "UTC"], ["GMT", "UTC"]],
        )
        self.assertIn('"Africa/Accra":', go_table)
        self.assertIn('"Africa/Abidjan",', go_table)
        self.assertNotIn('"UTC":', go_table)
        # The canonical table lists exactly the manifest canonical
        # names, in order, and no alias.
        self.assertIn("var timezoneCanonicalNames = []string{", go_canonical)
        self.assertIn('\t"Africa/Abidjan",\n\t"UTC",\n}', go_canonical)
        self.assertNotIn("Africa/Accra", go_canonical)

    def test_backzone_is_not_an_input(self) -> None:
        self.assertNotIn("backzone", gen.PROFILE_FILES)
        self.assertIn("backward", gen.PROFILE_FILES)

    def test_link_chains_resolve_to_stored_canonical(self) -> None:
        files = dict(BASE_FILES)
        files["backward"] += "Link\tAfrica/Accra\tAfrica/Timbuktu\n"
        manifest, _, _ = self.generate(files)
        self.assertIn(["Africa/Timbuktu", "Africa/Abidjan"], json.loads(manifest)["aliases"])

    def test_rejects_bad_profiles(self) -> None:
        cases = {
            "empty version": (BASE_FILES, ""),
            "duplicate zone": ({**BASE_FILES, "asia": "Zone\tAfrica/Abidjan\t0\t-\tGMT\n"}, "2026e"),
            "zone and link": ({**BASE_FILES, "backward": "Link\tAfrica/Abidjan\tAfrica/Abidjan\n"}, "2026e"),
            "duplicate link": (
                {**BASE_FILES, "backward": BASE_FILES["backward"] + "Link\tAfrica/Abidjan\tAfrica/Accra\n"},
                "2026e",
            ),
            "unknown target": ({**BASE_FILES, "backward": "Link\tNowhere/Zone\tAfrica/Accra\n"}, "2026e"),
            "alias cycle": (
                {**BASE_FILES, "backward": "Link\tAfrica/Accra\tAfrica/Bamako\nLink\tAfrica/Bamako\tAfrica/Accra\n"},
                "2026e",
            ),
            "missing factory": ({**BASE_FILES, "factory": ""}, "2026e"),
            "alias to factory": (
                {**BASE_FILES, "backward": BASE_FILES["backward"] + "Link\tFactory\tSomewhere/Zone\n"},
                "2026e",
            ),
            "malformed zone line": ({**BASE_FILES, "asia": "Zone\n"}, "2026e"),
            "malformed link line": (
                {**BASE_FILES, "backward": BASE_FILES["backward"] + "Link\tAfrica/Abidjan\n"},
                "2026e",
            ),
            "missing utc zones": ({**BASE_FILES, "etcetera": ""}, "2026e"),
            "lowercase collision": (
                {**BASE_FILES, "backward": BASE_FILES["backward"] + "Link\tEtc/UTC\tafrica/accra\n"},
                "2026e",
            ),
            "host-dependent alias": (
                {**BASE_FILES, "backward": BASE_FILES["backward"] + "Link\tEtc/UTC\tLocal\n"},
                "2026e",
            ),
            "name over server bound": (
                {**BASE_FILES, "backward": BASE_FILES["backward"] + f"Link\tEtc/UTC\t{'A' * 65}\n"},
                "2026e",
            ),
        }
        for name, (files, version) in cases.items():
            with self.subTest(name=name), self.assertRaises(ValueError):
                self.generate(files, version)

    def test_missing_profile_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = write_profile(Path(tmp), BASE_FILES)
            (root / "backward").unlink()
            with self.assertRaises(ValueError):
                gen.generate(root)

    def test_check_mode_reports_stale_outputs(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = write_profile(Path(tmp), BASE_FILES)
            # The synthetic profile differs from the committed tables.
            self.assertEqual(gen.main(["--check", str(root)]), 1)
            self.assertEqual(gen.main([str(root / "does-not-exist")]), 1)

    def test_check_mode_reports_missing_outputs_as_stale(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = write_profile(Path(tmp) / "src", BASE_FILES)
            original = (gen.MANIFEST_PATH, gen.GO_ALIAS_TABLE_PATH, gen.GO_CANONICAL_TABLE_PATH)
            gen.MANIFEST_PATH = Path(tmp) / "missing-manifest.json"
            gen.GO_ALIAS_TABLE_PATH = Path(tmp) / "missing-aliases.go"
            gen.GO_CANONICAL_TABLE_PATH = Path(tmp) / "missing-canonical.go"
            try:
                self.assertEqual(gen.main(["--check", str(root)]), 1)
            finally:
                gen.MANIFEST_PATH, gen.GO_ALIAS_TABLE_PATH, gen.GO_CANONICAL_TABLE_PATH = original

    def test_module_entry_point_exits_with_main_status(self) -> None:
        # --check against the synthetic profile: the committed tables
        # differ, so the entry point must exit 1 without writing.
        with tempfile.TemporaryDirectory() as tmp:
            root = write_profile(Path(tmp), BASE_FILES)
            argv = ["generate_timezone_tables.py", "--check", str(root)]
            with mock.patch.object(sys, "argv", argv), self.assertRaises(SystemExit) as exit_:
                runpy.run_module("generate_timezone_tables", run_name="__main__")
            self.assertEqual(exit_.exception.code, 1)

    def test_write_then_check_round_trip(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = write_profile(Path(tmp) / "src", BASE_FILES)
            manifest_path = Path(tmp) / "manifest.json"
            go_path = Path(tmp) / "aliases.go"
            canonical_path = Path(tmp) / "canonical.go"
            original = (gen.MANIFEST_PATH, gen.GO_ALIAS_TABLE_PATH, gen.GO_CANONICAL_TABLE_PATH)
            gen.MANIFEST_PATH = manifest_path
            gen.GO_ALIAS_TABLE_PATH = go_path
            gen.GO_CANONICAL_TABLE_PATH = canonical_path
            try:
                self.assertEqual(gen.main([str(root)]), 0)
                self.assertEqual(gen.main(["--check", str(root)]), 0)
            finally:
                gen.MANIFEST_PATH, gen.GO_ALIAS_TABLE_PATH, gen.GO_CANONICAL_TABLE_PATH = original
            self.assertIn("Africa/Accra", manifest_path.read_text(encoding="utf-8"))
            self.assertIn("Africa/Accra", go_path.read_text(encoding="utf-8"))
            self.assertIn('"Africa/Abidjan",', canonical_path.read_text(encoding="utf-8"))
            self.assertNotIn("Africa/Accra", canonical_path.read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
