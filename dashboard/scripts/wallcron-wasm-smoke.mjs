#!/usr/bin/env node
/**
 * Smoke-tests the built schedule preview WebAssembly bundle in Node:
 * loads public/wasm/manifest.json, the hashed wasm_exec.js and wasm
 * it names, and checks the bridge answers fold, gap, skipped-day,
 * no-occurrence and invalid cases with the server engine's
 * semantics. This is the end-to-end proof that the bundle the
 * dashboard serves actually runs; the Go unit tests cover the same
 * logic natively, and CI runs this after building the bundle.
 *
 * Run `make dashboard/wasm` first, then
 * `node dashboard/scripts/wallcron-wasm-smoke.mjs`.
 */
import { readFileSync } from "node:fs"
import { dirname, join } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const publicDir = join(dirname(fileURLToPath(import.meta.url)), "..", "public")
const manifest = JSON.parse(readFileSync(join(publicDir, "wasm", "manifest.json"), "utf8"))
const manifestShapes = {
    wallcronVersion: /^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/,
    wasm: /^\/wasm\/wallcron\.[0-9a-f]{16}\.wasm$/,
    wasmExec: /^\/wasm\/wasm_exec\.[0-9a-f]{16}\.js$/,
}
for (const [key, shape] of Object.entries(manifestShapes)) {
    if (typeof manifest[key] !== "string" || !shape.test(manifest[key])) {
        throw new Error(`manifest.json: malformed ${key}; run make dashboard/wasm`)
    }
}

await import(pathToFileURL(join(publicDir, manifest.wasmExec)).href)
const go = new globalThis.Go()
const bytes = readFileSync(join(publicDir, manifest.wasm))
const { instance } = await WebAssembly.instantiate(bytes, go.importObject)
// The Go program registers its callback and then blocks forever, as
// it does in the worker; do not await its exit.
void go.run(instance)
for (let attempt = 0; typeof globalThis.chronoverseSchedulePreview !== "function"; attempt++) {
    if (attempt > 100) throw new Error("wasm bundle did not register chronoverseSchedulePreview")
    await new Promise((resolve) => setTimeout(resolve, 10))
}

const cases = [
    // Fall-back fold: a star schedule fires at both instants of the
    // repeated wall time, a fixed-time schedule only at the first.
    [{ expression: "0 * * * *", timezone: "America/New_York", after: "2026-11-01T05:30:00Z" },
        { ok: true, next: "2026-11-01T06:00:00Z" }],
    [{ expression: "30 1 * * *", timezone: "America/New_York", after: "2026-11-01T06:15:00Z" },
        { ok: true, next: "2026-11-02T06:30:00Z" }],
    // Spring-forward gap: 02:30 does not occur that day.
    [{ expression: "30 2 * * *", timezone: "America/New_York", after: "2026-03-08T05:00:00Z" },
        { ok: true, next: "2026-03-09T06:30:00Z" }],
    // Pacific/Apia skipped 2011-12-30 entirely.
    [{ expression: "0 0 30 12 *", timezone: "Pacific/Apia", after: "2011-12-29T11:00:00Z" },
        { ok: true, next: "2012-12-29T10:00:00Z" }],
    // Permanent daylight time: the offset lets the dashboard
    // render 09:00 local without the browser's Intl rules.
    [{ expression: "0 9 * * *", timezone: "America/Asuncion", after: "2027-07-01T00:00:00Z" },
        { ok: true, next: "2027-07-01T12:00:00Z", nextOffsetSeconds: -10800 }],
    // A zone only embedded timezone data can resolve in a browser.
    [{ expression: "0 9 * * *", timezone: "America/Coyhaique", after: "2026-01-01T00:00:00Z" },
        { ok: true, timezone: "America/Coyhaique" }],
    [{ expression: "0 0 30 2 *", timezone: "UTC", after: "2026-01-01T00:00:00Z" },
        { ok: false, errorKind: "no_occurrence" }],
    [{ expression: "30 2 */100 10 */7", timezone: "Australia/Sydney", after: "2026-01-01T00:00:00Z" },
        { ok: false, errorKind: "no_occurrence" }],
    [{ expression: "60 * * * *", timezone: "UTC", after: "2026-01-01T00:00:00Z" },
        { ok: false, errorKind: "invalid_expression" }],
    [{ expression: "0 9 * * *", timezone: "America/New_Zone", after: "2026-01-01T00:00:00Z" },
        { ok: false, errorKind: "invalid_timezone" }],
]

for (const [request, want] of cases) {
    const got = JSON.parse(globalThis.chronoverseSchedulePreview(JSON.stringify(request)))
    for (const [key, value] of Object.entries(want)) {
        if (got[key] !== value) {
            throw new Error(
                `preview ${JSON.stringify(request)}: ${key} = ${JSON.stringify(got[key])}, ` +
                `want ${JSON.stringify(value)} (full response ${JSON.stringify(got)})`,
            )
        }
    }
    if (typeof got.message === "string" && got.message.includes("wallcron")) {
        throw new Error(`preview ${JSON.stringify(request)} leaks library vocabulary: ${got.message}`)
    }
}

console.log(`wallcron-wasm-smoke: ${cases.length} cases passed (wallcron ${manifest.wallcronVersion})`)
process.exit(0)
