import { afterEach, expect, it, vi } from "vitest"
import {
    createSchedulePreviewMessageHandler,
    fetchWallcronManifest,
    installSchedulePreviewWorker,
    type SchedulePreviewWorkerDependencies,
    type SchedulePreviewWorkerScope,
    type WallcronManifest,
} from "./schedule-preview-worker"

const manifest: WallcronManifest = {
    wallcronVersion: "v1.0.0",
    wasm: "/wasm/wallcron.0123456789abcdef.wasm",
    wasmExec: "/wasm/wasm_exec.fedcba9876543210.js",
}
const request = {
    id: 7,
    expression: "0 9 * * *",
    timezone: "UTC",
    after: "2026-01-01T00:00:00.000Z",
}

afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
    delete globalThis.Go
    delete globalThis.chronoverseSchedulePreview
    delete (globalThis as Record<string, unknown>).__fakeGo
})

function dependencies(
    overrides: Partial<SchedulePreviewWorkerDependencies> = {},
): SchedulePreviewWorkerDependencies & { posted: unknown[] } {
    const posted: unknown[] = []
    return {
        posted,
        fetchManifest: vi.fn(async () => manifest),
        loadPreview: vi.fn(async () => () => JSON.stringify({
            ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0,
        })),
        postMessage: (message) => posted.push(message),
        ...overrides,
    }
}

it("loads the bundle once and answers requests by id", async () => {
    const deps = dependencies()
    const handler = createSchedulePreviewMessageHandler(deps)
    await handler({ data: request })
    await handler({ data: { ...request, id: 8 } })
    expect(deps.fetchManifest).toHaveBeenCalledOnce()
    expect(deps.loadPreview).toHaveBeenCalledOnce()
    expect(deps.posted).toEqual([
        { id: 7, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 },
        { id: 8, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 },
    ])
})

it("passes the request fields to the preview function as JSON", async () => {
    const preview = vi.fn(() => JSON.stringify({
        ok: false, errorKind: "no_occurrence", message: "never",
    }))
    const deps = dependencies({ loadPreview: vi.fn(async () => preview) })
    await createSchedulePreviewMessageHandler(deps)({ data: request })
    expect(preview).toHaveBeenCalledWith(JSON.stringify({
        expression: "0 9 * * *", timezone: "UTC", after: "2026-01-01T00:00:00.000Z",
    }))
    expect(deps.posted).toEqual([
        { id: 7, ok: false, errorKind: "no_occurrence", message: "never" },
    ])
})

it("ignores malformed requests", async () => {
    const deps = dependencies()
    const handler = createSchedulePreviewMessageHandler(deps)
    for (const data of [
        null,
        "noise",
        { ...request, id: "7" },
        { ...request, expression: 9 },
        { ...request, timezone: null },
        { ...request, after: undefined },
    ]) {
        await handler({ data })
    }
    expect(deps.posted).toEqual([])
    expect(deps.fetchManifest).not.toHaveBeenCalled()
})

it("answers unavailable on load failure and retries the next request", async () => {
    // The load itself retries once with a fresh manifest (the
    // rolling-deploy window), so the manifest must fail twice
    // before the request answers unavailable; the next request
    // then loads again rather than replaying a cached failure.
    let attempts = 0
    const deps = dependencies({
        fetchManifest: vi.fn(async () => {
            attempts++
            if (attempts <= 2) throw new Error("manifest 404")
            return manifest
        }),
    })
    const handler = createSchedulePreviewMessageHandler(deps)
    await handler({ data: request })
    expect(deps.posted).toEqual([{
        id: 7, ok: false, errorKind: "unavailable", message: "Schedule preview is unavailable",
    }])
    await handler({ data: request })
    expect(deps.posted[1]).toMatchObject({ id: 7, ok: true })
})

it("answers unavailable when the preview throws or returns malformed JSON", async () => {
    for (const preview of [
        () => { throw new Error("wasm trap") },
        () => "not json",
        () => JSON.stringify({ ok: "yes" }),
    ]) {
        const deps = dependencies({ loadPreview: vi.fn(async () => preview) })
        await createSchedulePreviewMessageHandler(deps)({ data: request })
        expect(deps.posted).toEqual([{
            id: 7, ok: false, errorKind: "unavailable",
            message: "Schedule preview is unavailable",
        }])
    }
})

it("reloads the bundle after the preview itself fails", async () => {
    let loads = 0
    const deps = dependencies({
        loadPreview: vi.fn(async () => {
            loads++
            return loads === 1
                ? () => { throw new Error("wasm trap") }
                : () => JSON.stringify({ ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
        }),
    })
    const handler = createSchedulePreviewMessageHandler(deps)
    await handler({ data: request })
    expect(deps.posted[0]).toMatchObject({ ok: false, errorKind: "unavailable" })
    await handler({ data: request })
    expect(deps.posted[1]).toMatchObject({ ok: true })
    expect(deps.fetchManifest).toHaveBeenCalledTimes(2)
})

it("fetches and validates the manifest without caching it", async () => {
    const fetchMock = vi.fn(async () => ({
        ok: true, status: 200, json: async () => manifest,
    }))
    vi.stubGlobal("fetch", fetchMock)
    await expect(fetchWallcronManifest()).resolves.toEqual(manifest)
    expect(fetchMock).toHaveBeenCalledWith("/wasm/manifest.json", { cache: "no-cache" })

    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: false, status: 404 })))
    await expect(fetchWallcronManifest()).rejects.toThrow("404")

    for (const body of [
        {},
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm" },
        { wallcronVersion: 1, wasm: "/wasm/x.wasm", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: 2, wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm", wasmExec: null },
        { wallcronVersion: "", wasm: "/wasm/x.wasm", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm", wasmExec: "  " },
        // Asset paths must be site-root absolute exactly as
        // generated: relative, protocol-relative and cross-origin
        // paths, and padded or otherwise decorated spellings, are
        // malformed rather than trimmed or resolved.
        { wallcronVersion: "v1.0.0", wasm: "wasm/x.wasm", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "./wasm/x.wasm", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "../wasm/x.wasm", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "//cdn.example.com/x.wasm", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "https://cdn.example.com/x.wasm", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: " /wasm/x.wasm", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm ", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm?v=1", wasmExec: "/wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm", wasmExec: "wasm/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm", wasmExec: "//cdn.example.com/x.js" },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm", wasmExec: "/wasm/x.js " },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm", wasmExec: "/wasm\\x.js" },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/x.wasm", wasmExec: "/wasm/x.js#fragment" },
        // Out-of-contract shapes the build script never generates:
        // empty, short or uppercase hashes, unhashed names, the
        // right names under another directory, swapped asset
        // kinds, and a version that is not a module version.
        { wallcronVersion: "v1.0.0", wasm: "/wasm/wallcron..wasm", wasmExec: manifest.wasmExec },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/wallcron.abc.wasm", wasmExec: manifest.wasmExec },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/wallcron.0123456789ABCDEF.wasm", wasmExec: manifest.wasmExec },
        { wallcronVersion: "v1.0.0", wasm: "/wasm/wallcron.wasm", wasmExec: manifest.wasmExec },
        { wallcronVersion: "v1.0.0", wasm: "/other/wallcron.0123456789abcdef.wasm", wasmExec: manifest.wasmExec },
        { wallcronVersion: "v1.0.0", wasm: manifest.wasm, wasmExec: "/other.js" },
        { wallcronVersion: "v1.0.0", wasm: manifest.wasm, wasmExec: "/wasm/wasm_exec..js" },
        { wallcronVersion: "v1.0.0", wasm: manifest.wasmExec, wasmExec: manifest.wasm },
        { wallcronVersion: " v1 ", wasm: manifest.wasm, wasmExec: manifest.wasmExec },
        { wallcronVersion: "v1.0", wasm: manifest.wasm, wasmExec: manifest.wasmExec },
        { wallcronVersion: "1.0.0", wasm: manifest.wasm, wasmExec: manifest.wasmExec },
    ]) {
        vi.stubGlobal("fetch", vi.fn(async () => ({
            ok: true, status: 200, json: async () => body,
        })))
        await expect(fetchWallcronManifest()).rejects.toThrow("malformed")
    }
})

let fakeExecModules = 0

/**
 * A fake wasm_exec.js module URL: importing it registers the fake Go
 * runtime, as the real script registers globalThis.Go. Each call is
 * a distinct module URL so the import side effect runs again, and
 * run() registers the preview and then blocks forever, as the real
 * Go program does.
 */
function stubGoRuntime(register: () => void): string {
    class FakeGo {
        importObject = {}
        run() {
            register()
            return new Promise<void>(() => {})
        }
    }
    ;(globalThis as Record<string, unknown>).__fakeGo = FakeGo
    fakeExecModules++
    return `data:text/javascript,globalThis.Go=globalThis.__fakeGo;//${fakeExecModules}`
}

/**
 * The real loader starts at most one Go instance per worker, so
 * each direct load test imports a fresh module, as a fresh worker
 * would. Tests that load again after an instance has started use
 * one module on purpose and say so.
 */
async function freshLoadWallcronPreview() {
    vi.resetModules()
    return (await import("./schedule-preview-worker")).loadWallcronPreview
}

it("imports wasm_exec, streams the bundle and returns the registered preview", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const preview = () => "{}"
    const wasmExec = stubGoRuntime(() => {
        globalThis.chronoverseSchedulePreview = preview
    })
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    const instantiateStreaming = vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    const loaded = await loadWallcronPreview({ ...manifest, wasmExec })
    expect(loaded).toBe(preview)
    expect(instantiateStreaming).toHaveBeenCalledOnce()
})

it("falls back to buffered instantiation when streaming fails", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const preview = () => "{}"
    const wasmExec = stubGoRuntime(() => {
        globalThis.chronoverseSchedulePreview = preview
    })
    const fetchMock = vi.fn(async () => ({
        ok: true, status: 200, arrayBuffer: async () => new ArrayBuffer(8),
    }))
    vi.stubGlobal("fetch", fetchMock)
    vi.spyOn(WebAssembly, "instantiateStreaming").mockRejectedValue(new Error("bad MIME"))
    const instantiate = vi.spyOn(WebAssembly, "instantiate")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as never)
    await expect(loadWallcronPreview({ ...manifest, wasmExec })).resolves.toBe(preview)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(instantiate).toHaveBeenCalledOnce()
})

it("fails when the buffered fallback fetch also fails", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const wasmExec = stubGoRuntime(() => {})
    let fetches = 0
    vi.stubGlobal("fetch", vi.fn(async () => {
        fetches++
        return fetches === 1
            ? { ok: true, status: 200 }
            : { ok: false, status: 503 }
    }))
    vi.spyOn(WebAssembly, "instantiateStreaming").mockRejectedValue(new Error("bad MIME"))
    await expect(loadWallcronPreview({ ...manifest, wasmExec })).rejects.toThrow("503")
})

it("waits for the preview to register", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const preview = () => "{}"
    const wasmExec = stubGoRuntime(() => {
        setTimeout(() => {
            globalThis.chronoverseSchedulePreview = preview
        }, 25)
    })
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    await expect(loadWallcronPreview({ ...manifest, wasmExec })).resolves.toBe(preview)
})

it("fails when the runtime, bundle or entrypoint is missing", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 4",
    })).rejects.toThrow("runtime did not register")

    const wasmExec = stubGoRuntime(() => {})
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: false, status: 503 })))
    await expect(loadWallcronPreview({ ...manifest, wasmExec })).rejects.toThrow("503")

    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    const silentExec = stubGoRuntime(() => {})
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: silentExec,
    })).rejects.toThrow("did not register its entrypoint")
})

it("retries the load once after the bundle import itself rejects", async () => {
    // A rejected dynamic import is cached in the worker module map
    // under its URL, so the retry loads through a freshly fetched
    // manifest and a cache-busted import URL; the same request
    // then succeeds instead of answering unavailable.
    let attempts = 0
    const deps = dependencies({
        loadPreview: vi.fn(async () => {
            attempts++
            if (attempts === 1) throw new Error("import failed")
            return () => JSON.stringify({ ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
        }),
    })
    const handler = createSchedulePreviewMessageHandler(deps)
    await handler({ data: request })
    expect(deps.posted).toEqual([
        { id: 7, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 },
    ])
    expect(deps.fetchManifest).toHaveBeenCalledTimes(2)
    expect(deps.loadPreview).toHaveBeenCalledTimes(2)
})

it("retries with the new manifest when a rolling deploy splits generations", async () => {
    // The first manifest names assets the answering replica does
    // not have (the other dashboard generation); refetching the
    // manifest lands on the new generation and the load succeeds.
    const nextManifest: WallcronManifest = {
        wallcronVersion: "v1.1.0",
        wasm: "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm",
        wasmExec: "/wasm/wasm_exec.bbbbbbbbbbbbbbbb.js",
    }
    let manifests = 0
    const deps = dependencies({
        fetchManifest: vi.fn(async () => (++manifests === 1 ? manifest : nextManifest)),
        loadPreview: vi.fn(async (loaded: WallcronManifest) => {
            if (loaded !== nextManifest) throw new Error("bundle failed to load (404)")
            return () => JSON.stringify({
                ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0,
            })
        }),
    })
    await createSchedulePreviewMessageHandler(deps)({ data: request })
    expect(deps.posted).toEqual([
        { id: 7, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 },
    ])
    expect(deps.loadPreview).toHaveBeenNthCalledWith(1, manifest)
    expect(deps.loadPreview).toHaveBeenNthCalledWith(2, nextManifest)
})

it("keeps the request id when the bridge response carries its own", async () => {
    const deps = dependencies({
        loadPreview: vi.fn(async () => () => JSON.stringify({
            id: 999, ok: true, next: "2026-01-01T09:00:00Z",
            timezone: "UTC", nextOffsetSeconds: 0,
        })),
    })
    await createSchedulePreviewMessageHandler(deps)({ data: request })
    expect(deps.posted).toEqual([
        { id: 7, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 },
    ])
})

it("shares one load across concurrent requests", async () => {
    let releaseLoad: (_preview: () => string) => void = () => {}
    const deps = dependencies({
        loadPreview: vi.fn(() => new Promise<() => string>((resolve) => {
            releaseLoad = resolve
        })),
    })
    const handler = createSchedulePreviewMessageHandler(deps)
    const first = handler({ data: request })
    const second = handler({ data: { ...request, id: 8 } })
    await vi.waitFor(() => expect(deps.loadPreview).toHaveBeenCalledOnce())
    releaseLoad(() => JSON.stringify({ ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 }))
    await Promise.all([first, second])
    expect(deps.fetchManifest).toHaveBeenCalledOnce()
    expect(deps.posted).toEqual([
        { id: 7, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 },
        { id: 8, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 },
    ])
})

it("concurrent failures do not clear a newer load", async () => {
    // Two requests share a preview that throws. The first failure
    // answers unavailable and a third request immediately starts a
    // fresh load (modelled reentrantly from postMessage, the only
    // interleaving that can start one between the two failures);
    // the second failure must not clear that newer load, or a
    // fourth request would start yet another instance.
    let loads = 0
    const posted: unknown[] = []
    let third: Promise<void> | null = null
    const deps = dependencies({
        loadPreview: vi.fn(async () => {
            loads++
            return loads === 1
                ? () => { throw new Error("wasm trap") }
                : () => JSON.stringify({ ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
        }),
        postMessage: (message) => {
            posted.push(message)
            if (!third) third = handler({ data: { ...request, id: 9 } })
        },
    })
    const handler = createSchedulePreviewMessageHandler(deps)
    await Promise.all([
        handler({ data: request }),
        handler({ data: { ...request, id: 8 } }),
    ])
    await third
    await handler({ data: { ...request, id: 10 } })
    expect(loads).toBe(2)
    expect(posted).toContainEqual({ id: 9, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
    expect(posted).toContainEqual({ id: 10, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
})

it("retries loadWallcronPreview after a rejected wasm_exec import", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const preview = () => "{}"
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,throw new Error('exec boom')",
    })).rejects.toThrow("exec boom")
    expect(globalThis.Go).toBeUndefined()
    expect(globalThis.chronoverseSchedulePreview).toBeUndefined()

    const wasmExec = stubGoRuntime(() => {
        globalThis.chronoverseSchedulePreview = preview
    })
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    await expect(loadWallcronPreview({ ...manifest, wasmExec })).resolves.toBe(preview)
})

it("cache-busts path wasm_exec imports per attempt", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    // A path import gets a per-attempt query so a failed import in
    // the module map is not replayed on retry. In this test runtime
    // the path does not resolve, so both attempts reject and leave
    // no globals behind; the second already carries a query.
    await expect(loadWallcronPreview(manifest)).rejects.toThrow()
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "/wasm/wasm_exec.fedcba9876543210.js?already=1",
    })).rejects.toThrow()
    expect(globalThis.Go).toBeUndefined()
    expect(globalThis.chronoverseSchedulePreview).toBeUndefined()
})

it("never returns a stale preview global from an earlier instance", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const stale = () => "stale"
    globalThis.chronoverseSchedulePreview = stale
    globalThis.Go = class {} as unknown as typeof globalThis.Go
    // This wasm_exec registers nothing: the stale Go and preview
    // globals must not satisfy the load.
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 'registers nothing'",
    })).rejects.toThrow("runtime did not register")
    expect(globalThis.Go).toBeUndefined()
    expect(globalThis.chronoverseSchedulePreview).toBeUndefined()
})

it("fails fast when go.run rejects or exits before registering", async () => {
    let loadWallcronPreview = await freshLoadWallcronPreview()
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)

    class RejectingGo {
        importObject = {}
        run() {
            return Promise.reject(new Error("go run exploded"))
        }
    }
    ;(globalThis as Record<string, unknown>).__fakeGo = RejectingGo
    fakeExecModules++
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: `data:text/javascript,globalThis.Go=globalThis.__fakeGo;//${fakeExecModules}`,
    })).rejects.toThrow("go run exploded")
    expect(globalThis.chronoverseSchedulePreview).toBeUndefined()

    class RejectingValueGo {
        importObject = {}
        run() {
            return Promise.reject("go run exploded as a string")
        }
    }
    loadWallcronPreview = await freshLoadWallcronPreview()
    ;(globalThis as Record<string, unknown>).__fakeGo = RejectingValueGo
    fakeExecModules++
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: `data:text/javascript,globalThis.Go=globalThis.__fakeGo;//${fakeExecModules}`,
    })).rejects.toThrow("failed to run")

    class ExitingGo {
        importObject = {}
        run() {
            return Promise.resolve()
        }
    }
    loadWallcronPreview = await freshLoadWallcronPreview()
    ;(globalThis as Record<string, unknown>).__fakeGo = ExitingGo
    fakeExecModules++
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: `data:text/javascript,globalThis.Go=globalThis.__fakeGo;//${fakeExecModules}`,
    })).rejects.toThrow("exited before registering")
})

it("never returns a late registration from a superseded instance", async () => {
    // The first instance registers only after the poll has timed
    // out. A retry in this worker must not start a second instance
    // whose poll the late registration could satisfy, caching the
    // superseded entrypoint while the retry's instance leaks: the
    // retry fails at once and the client terminates the worker.
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const stale = () => "stale"
    let runs = 0
    let registerLate = () => {}
    const wasmExec = stubGoRuntime(() => {
        runs++
        // The late registration is triggered manually below rather
        // than by a timer racing the poll timeout, which load on
        // the test machine could invert.
        registerLate = () => {
            globalThis.chronoverseSchedulePreview = stale
        }
    })
    const fetchMock = vi.fn(async () => ({ ok: true, status: 200 }))
    vi.stubGlobal("fetch", fetchMock)
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    await expect(loadWallcronPreview({ ...manifest, wasmExec }))
        .rejects.toThrow("did not register its entrypoint")
    await expect(loadWallcronPreview({ ...manifest, wasmExec }))
        .rejects.toThrow("already started in this worker")
    expect(runs).toBe(1)
    expect(fetchMock).toHaveBeenCalledOnce()
    // The superseded instance does register late, as feared; it was
    // still never handed out as a load result.
    registerLate()
    expect(globalThis.chronoverseSchedulePreview).toBe(stale)
})

it("refuses a second load after a successful one in the same worker", async () => {
    // After a trapped preview the handler drops its cached load and
    // retries; the real loader must refuse a second instance here
    // so the retry happens in the fresh worker the client starts.
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const preview = () => "{}"
    let runs = 0
    const wasmExec = stubGoRuntime(() => {
        runs++
        globalThis.chronoverseSchedulePreview = preview
    })
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    await expect(loadWallcronPreview({ ...manifest, wasmExec })).resolves.toBe(preview)
    await expect(loadWallcronPreview({ ...manifest, wasmExec }))
        .rejects.toThrow("already started in this worker")
    expect(runs).toBe(1)
})

it("refuses a concurrent load while one is in flight", async () => {
    const loadWallcronPreview = await freshLoadWallcronPreview()
    const preview = () => "{}"
    const wasmExec = stubGoRuntime(() => {
        globalThis.chronoverseSchedulePreview = preview
    })
    let releaseFetch: (_response: { ok: boolean; status: number }) => void = () => {}
    const fetchMock = vi.fn(() => new Promise<{ ok: boolean; status: number }>((resolve) => {
        releaseFetch = resolve
    }))
    vi.stubGlobal("fetch", fetchMock)
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    const first = loadWallcronPreview({ ...manifest, wasmExec })
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    await expect(loadWallcronPreview({ ...manifest, wasmExec }))
        .rejects.toThrow("already in flight")
    releaseFetch({ ok: true, status: 200 })
    await expect(first).resolves.toBe(preview)
})

it("installs the message handler on the worker scope", async () => {
    const posted: unknown[] = []
    const scope: SchedulePreviewWorkerScope = {
        onmessage: null,
        postMessage: (message: unknown) => posted.push(message),
    }
    installSchedulePreviewWorker(scope, dependencies({
        postMessage: (message) => scope.postMessage(message),
    }))
    scope.onmessage?.({ data: request } as MessageEvent)
    await vi.waitFor(() => expect(posted).toHaveLength(1))
    expect(posted[0]).toMatchObject({ id: 7, ok: true })

    // Default dependencies fetch the manifest and bind postMessage
    // to the scope; a failed manifest answers unavailable.
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: false, status: 404 })))
    const defaultScope: SchedulePreviewWorkerScope = {
        onmessage: null,
        postMessage: vi.fn(),
    }
    installSchedulePreviewWorker(defaultScope)
    defaultScope.onmessage?.({ data: request } as MessageEvent)
    await vi.waitFor(() => expect(defaultScope.postMessage).toHaveBeenCalledOnce())
    expect(defaultScope.postMessage).toHaveBeenCalledWith({
        id: 7, ok: false, errorKind: "unavailable",
        message: "Schedule preview is unavailable",
    })
})

it("binds the handler to the worker global scope in the entrypoint", async () => {
    const posted: unknown[] = []
    const scope: SchedulePreviewWorkerScope = {
        onmessage: null,
        postMessage: (message: unknown) => posted.push(message),
    }
    vi.stubGlobal("self", scope)
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: false, status: 404 })))
    vi.resetModules()
    await import("./wallcron.worker")
    expect(scope.onmessage).toBeTypeOf("function")
    scope.onmessage?.({ data: request } as MessageEvent)
    await vi.waitFor(() => expect(posted).toHaveLength(1))
    expect(posted[0]).toMatchObject({ id: 7, ok: false, errorKind: "unavailable" })
    vi.resetModules()
})
