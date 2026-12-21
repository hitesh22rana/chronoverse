#!/usr/bin/env python3
"""Generate the shared timezone manifest and the Go timezone tables.

The single source of truth for which timezone names the server stores
(canonical) and which names are aliases of them is the build profile of
the deployment image's tzdata package, not whatever tzdata.zi happens
to be installed on the machine running the generator. A host tzdata.zi
can be built with extra inputs (for example Debian/Ubuntu build it
with ``backzone``, which turns merged names such as Africa/Accra back
into separate Zone entries with pre-1970 history), while the Alpine
package in the deployment image links those names to their canonical
zone (Africa/Accra -> Africa/Abidjan). Generating the tables from the
host file therefore splits one schedule into two canonical keys.

Profile (Alpine 3.25 main/tzdata APKBUILD, the package the Dockerfile
installs as ``tzdata>=2026f-r0`` on alpine:3.25.1):

- IANA tzdata release matching the Dockerfile floor (2026f).
- Input files, in APKBUILD order: africa, antarctica, asia,
  australasia, europe, northamerica, southamerica, etcetera, backward,
  factory. ``backzone`` is deliberately not an input.
- ``zic -b fat`` with no ``-r`` truncation for the main tree, so
  canonical zones keep their full history (pre-1970 transitions of
  canonical zones such as Asia/Manila are present); merged names are
  Link entries from ``backward`` and share the canonical zone's file.

Outputs, all committed and verified offline by the Go alignment test:

- ``scripts/timezone/timezone-manifest.json``: version, profile,
  canonical names, and alias -> stored canonical pairs. The dashboard
  catalog generator must consume this manifest (canonical +
  aliases) instead of parsing a tzdata.zi of its own.
- ``internal/pkg/cronschedule/timezone_aliases.go``: the same alias
  pairs as the Go table.
- ``internal/pkg/cronschedule/timezone_canonical.go``: the canonical
  names as the Go table backing case-insensitive resolution.

Canonical names are the profile's Zone lines minus the host-dependent
Factory and the UTC-denoting Etc/UTC and Etc/GMT, plus UTC itself.
Aliases are the profile's Link lines resolved through any link chains
to the stored canonical name (UTC links resolve to UTC and drop out,
since UTC is canonical), plus Etc/UTC and Etc/GMT, which are Zone
lines the server stores as UTC.

Usage: download and extract the IANA release for the Dockerfile floor
(https://www.iana.org/time-zones/repository/releases/tzdata<version>.tar.gz),
then run:

    python3 scripts/timezone/generate_timezone_tables.py <extracted-dir>

``--check <extracted-dir>`` regenerates in memory and fails if any
committed output differs, without writing.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

# Alpine 3.25 main/tzdata APKBUILD `_timezones`, in order. `backzone`
# is absent there and must stay absent here.
PROFILE_FILES = (
    "africa",
    "antarctica",
    "asia",
    "australasia",
    "europe",
    "northamerica",
    "southamerica",
    "etcetera",
    "backward",
    "factory",
)

HOST_ZONES = frozenset({"Factory", "Local", "localtime", "posixrules"})
UTC_ZONES = frozenset({"Etc/UTC", "Etc/GMT"})
MAX_TIMEZONE_LENGTH = 64  # cronschedule.MaxTimezoneLength

REPO_ROOT = Path(__file__).resolve().parents[2]
MANIFEST_PATH = REPO_ROOT / "scripts/timezone/timezone-manifest.json"
GO_ALIAS_TABLE_PATH = REPO_ROOT / "internal/pkg/cronschedule/timezone_aliases.go"
GO_CANONICAL_TABLE_PATH = REPO_ROOT / "internal/pkg/cronschedule/timezone_canonical.go"


def parse_profile(source_dir: Path) -> tuple[str, list[str], dict[str, str]]:
    """Return (version, zone names, link name -> target) for the profile."""
    version = (source_dir / "version").read_text(encoding="utf-8").strip()
    if not version:
        raise ValueError(f"{source_dir}/version is empty; not an IANA tzdata release")
    zones: list[str] = []
    links: dict[str, str] = {}
    for name in PROFILE_FILES:
        path = source_dir / name
        if not path.is_file():
            raise ValueError(f"{path} missing; not an IANA tzdata release directory")
        for line in path.read_text(encoding="utf-8").splitlines():
            fields = line.split()
            if not fields or fields[0].startswith("#"):
                continue
            if fields[0] == "Zone":
                if len(fields) < 2:
                    raise ValueError(f"malformed Zone line in {path}: {line!r}")
                zones.append(fields[1])
            elif fields[0] == "Link":
                if len(fields) < 3:
                    raise ValueError(f"malformed Link line in {path}: {line!r}")
                if fields[2] in links:
                    raise ValueError(f"duplicate Link name {fields[2]}")
                links[fields[2]] = fields[1]
    return version, zones, links


def resolve_aliases(zones: list[str], links: dict[str, str]) -> tuple[list[str], list[list[str]]]:
    """Derive the stored canonical names and alias -> canonical pairs."""
    zone_set = set(zones)
    if len(zone_set) != len(zones):
        raise ValueError("duplicate Zone names in profile inputs")
    overlap = zone_set & set(links)
    if overlap:
        raise ValueError(f"names that are both Zone and Link: {sorted(overlap)}")
    if not HOST_ZONES & zone_set == {"Factory"}:
        raise ValueError("expected Factory as the only host-dependent Zone")
    if not UTC_ZONES <= zone_set:
        raise ValueError("expected Etc/UTC and Etc/GMT Zone lines")

    canonical = sorted({"UTC"} | (zone_set - HOST_ZONES - UTC_ZONES))

    def stored(name: str) -> str:
        seen: set[str] = set()
        while name in links:
            if name in seen:
                raise ValueError(f"alias cycle through {name}")
            seen.add(name)
            name = links[name]
        if name not in zone_set:
            raise ValueError(f"alias resolves to unknown zone {name}")
        if name in HOST_ZONES:
            raise ValueError(f"alias resolves to host-dependent zone {name}")
        return "UTC" if name in UTC_ZONES else name

    aliases = {alias: stored(alias) for alias in links}
    aliases = {alias: target for alias, target in aliases.items() if alias != target}
    for zone in UTC_ZONES:
        aliases[zone] = "UTC"
    alias_pairs = sorted([alias, target] for alias, target in aliases.items())

    # The dashboard folds names through a lowercase map, so two names
    # that differ only by case must denote the same canonical zone.
    by_lower: dict[str, str] = {}
    for name, target in [(zone, zone) for zone in canonical] + alias_pairs:
        if len(name) > MAX_TIMEZONE_LENGTH:
            raise ValueError(f"timezone name over the server bound: {name}")
        if name in HOST_ZONES:
            raise ValueError(f"host-dependent timezone in table: {name}")
        previous = by_lower.setdefault(name.lower(), target)
        if previous != target:
            raise ValueError(f"lowercase collision: {name} denotes both {previous} and {target}")
    return canonical, alias_pairs


def render_manifest(version: str, canonical: list[str], alias_pairs: list[list[str]]) -> str:
    manifest = {
        "version": version,
        "profile": {
            "source": f"IANA tzdata {version} (tzdata{version}.tar.gz)",
            "deployment": "Alpine 3.25 tzdata package (Dockerfile alpine:3.25.1)",
            "files": list(PROFILE_FILES),
            "excludedFiles": ["backzone"],
            "zic": "zic -b fat, no -r truncation (main tree)",
        },
        "canonical": canonical,
        "aliases": alias_pairs,
    }
    return json.dumps(manifest, indent=2) + "\n"


def render_go_alias_table(version: str, alias_pairs: list[list[str]]) -> str:
    width = max(len(alias) for alias, _ in alias_pairs) + 2  # quotes
    lines = [
        "// Code generated by scripts/timezone/generate_timezone_tables.py. DO NOT EDIT.",
        "//",
        "//nolint:goconst,misspell // Generated IANA alias table: repeated targets and zone-name spellings are data, not constants or prose.",
        "package cronschedule",
        "",
        "// timezoneAliases maps IANA timezone alias names to the canonical",
        "// name the server stores for them, generated from the shared",
        "// manifest in scripts/timezone/timezone-manifest.json (IANA tzdata",
        f"// {version}, Alpine 3.25 tzdata build profile: the profile files",
        "// africa..factory including backward, excluding backzone, compiled",
        "// with zic -b fat and no -r truncation). Merged names such as",
        "// Africa/Accra are aliases of their canonical zone",
        "// (Africa/Abidjan), exactly as the deployment image links them;",
        "// a host tzdata.zi built with backzone would wrongly split them",
        "// into separate canonical zones. Regenerate with",
        "// scripts/timezone/generate_timezone_tables.py when the Dockerfile",
        "// tzdata floor moves, and regenerate the dashboard catalog from",
        "// the same manifest.",
        "var timezoneAliases = map[string]string{",
    ]
    for alias, target in alias_pairs:
        key = json.dumps(alias)
        lines.append(f"\t{key + ':':<{width + 1}} {json.dumps(target)},")
    lines.append("}")
    return "\n".join(lines) + "\n"


def render_go_canonical_table(version: str, canonical: list[str]) -> str:
    lines = [
        "// Code generated from scripts/timezone/timezone-manifest.json. DO NOT EDIT.",
        "//",
        "//nolint:goconst,misspell // Generated IANA name table: zone-name spellings are data, not constants or prose.",
        "package cronschedule",
        "",
        "// timezoneCanonicalNames lists every canonical IANA timezone name",
        "// in the shared manifest in scripts/timezone/timezone-manifest.json",
        f"// (IANA tzdata {version}, Alpine tzdata build profile; see",
        "// timezone_aliases.go). Together with the alias table it backs",
        "// case-insensitive timezone resolution: a supplied name is folded",
        "// through a lowercase index over both tables and stored under its",
        "// canonical spelling. The manifest alignment test pins this list",
        "// to the manifest, so regenerating the manifest without updating",
        "// this table fails there instead of silently dropping zones from",
        "// case-insensitive resolution.",
        "var timezoneCanonicalNames = []string{",
    ]
    for name in canonical:
        lines.append(f"\t{json.dumps(name)},")
    lines.append("}")
    return "\n".join(lines) + "\n"


def generate(source_dir: Path) -> tuple[str, str, str]:
    """Return the (manifest, Go alias table, Go canonical table) contents."""
    version, zones, links = parse_profile(source_dir)
    canonical, alias_pairs = resolve_aliases(zones, links)
    return (
        render_manifest(version, canonical, alias_pairs),
        render_go_alias_table(version, alias_pairs),
        render_go_canonical_table(version, canonical),
    )


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("source_dir", type=Path, help="extracted IANA tzdata release directory")
    parser.add_argument(
        "--check",
        action="store_true",
        help="fail if the committed manifest or Go tables differ; write nothing",
    )
    args = parser.parse_args(argv)
    try:
        manifest, go_alias_table, go_canonical_table = generate(args.source_dir)
    except (OSError, ValueError) as error:
        print(f"error: {error}", file=sys.stderr)
        return 1
    outputs = [
        (MANIFEST_PATH, manifest),
        (GO_ALIAS_TABLE_PATH, go_alias_table),
        (GO_CANONICAL_TABLE_PATH, go_canonical_table),
    ]
    if args.check:
        stale = [
            str(path)
            for path, content in outputs
            if not path.is_file() or path.read_text(encoding="utf-8") != content
        ]
        if stale:
            print(f"stale generated timezone tables: {', '.join(stale)}", file=sys.stderr)
            return 1
        print("timezone manifest and Go timezone tables are current")
        return 0
    for path, content in outputs:
        path.write_text(content, encoding="utf-8")
        print(f"wrote {path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
