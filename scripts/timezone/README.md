# Timezone tables

`timezone-manifest.json` is the single source of truth for the timezone
names the server stores (canonical) and the alias names it accepts.
The server resolves names through the wallcron library catalog
(`github.com/hitesh22rana/wallcron`, pinned in `go.mod`), and the Go
alignment test pins that catalog to this manifest: exact canonical-name
equality, and every manifest name and alias resolving as claimed. It
also pins the dashboard catalog to the manifest and the manifest
version to the Dockerfile timezone floor. wallcron's own catalog
identifier is opaque (it may carry a deviation suffix) and is not
compared; a wallcron upgrade is required only when its existing
catalog no longer satisfies those checks.
The dashboard catalog derives from the manifest:

- Dashboard: `dashboard/src/features/workflows/timezone-catalog.ts`
  must be generated from the manifest, not from a `tzdata.zi`:
  `timezoneCatalogVersion` is the manifest `version`,
  `canonicalTimezones` is the manifest `canonical` array verbatim, and
  `timezoneAliasEntries` is the manifest `aliases` array verbatim
  (alias -> stored canonical pairs, already resolved). No further
  filtering, resolving, or UTC special-casing is needed or allowed;
  the manifest already applies it.

## Why not tzdata.zi

A host `/usr/share/zoneinfo/tzdata.zi` is built with distributor-chosen
inputs. Debian/Ubuntu build it with `backzone` (header: `# ddeps
backzone zone.tab`, `# dataform rearguard`), which turns merged names
such as `Africa/Accra` back into separate Zone entries carrying
pre-1970 history. The deployment image (Alpine 3.25; the Dockerfile
floors `tzdata>=2026f-r0` and then verifies at build time that the
installed package is a 2026f revision, failing the build otherwise)
builds its package from the IANA release files
`africa antarctica asia australasia europe northamerica southamerica
etcetera backward factory` with `zic -b fat` and no `-r` truncation,
and without `backzone`; there `Africa/Accra` is a link to
`Africa/Abidjan` and both names share one file. Tables generated from
the host file therefore gave Accra and Abidjan different canonical
schedule keys, so an alias-only respelling could replace queued work,
reset the consecutive-failure count, and conflict on an idempotent
retry. The manifest records this profile explicitly.

Canonical names are the profile's Zone lines minus `Factory`,
`Etc/UTC`, and `Etc/GMT`, plus `UTC`. Aliases are the profile's Link
lines resolved to the stored canonical name, plus `Etc/UTC` and
`Etc/GMT` mapping to `UTC`. For tzdata 2026f that is 343 canonical
names and 254 aliases (597 accepted names).

## Regenerating

The Dockerfile build fails when Alpine's tzdata IANA release moves past
2026f (a same-release Alpine revision bump, e.g. `2026f-r1`, passes).
That failure is the signal to regenerate; do not just raise the floor.
To move to the new release, update the Dockerfile floor and its
build-time version check to the new version, then:

1. Download the matching IANA release,
   `https://www.iana.org/time-zones/repository/releases/tzdata<version>.tar.gz`,
   and extract it. Do not use a host `tzdata.zi`.
2. Run `python3 scripts/timezone/generate_timezone_tables.py <extracted-dir>`.
   This rewrites the manifest. The server catalog comes from wallcron,
   so if the new release changed catalog identifiers, moving also
   needs a wallcron release whose catalog matches the regenerated
   manifest. A release that only changes transition rules may be
   skipped by wallcron entirely, leaving its existing catalog correct;
   either way the alignment test fails until the canonical names and
   every name resolution agree.
3. Regenerate the dashboard catalog from the manifest:
   `node dashboard/scripts/generate-timezone-catalog.mjs`.
4. Update the count pins in the Go alignment test
   (`TestTimezoneManifestAndDashboardCatalogAlignment`) if the counts
   changed. That test verifies, offline, that the manifest version
   matches the Dockerfile floor, that wallcron's canonical names equal
   the manifest canonical names exactly, that the server stores every
   manifest canonical name as itself and every alias as claimed, and
   that the dashboard catalog equals the manifest exactly. It does not
   compare wallcron's opaque catalog identifier.

`generate_timezone_tables.py --check <extracted-dir>` verifies the
committed manifest against a release directory without writing. Generator tests:
`python3 -m unittest discover -s scripts/timezone -t scripts/timezone`.
