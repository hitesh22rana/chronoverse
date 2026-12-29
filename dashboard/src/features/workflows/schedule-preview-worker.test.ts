import { afterEach, expect, it, vi } from "vitest"
import {
    createSchedulePreviewMessageHandler,
    fetchWallcronManifest,
    installSchedulePreviewWorker,
    loadWallcronPreview,
    type SchedulePreviewWorkerDependencies,
    type SchedulePreviewWorkerScope,
    type WallcronManifest,
} from "./schedule-preview-worker"

const manifest: WallcronManifest = {
    wallcronVersion: "v1.0.0",
    wasm: "/wasm/wallcron.abc.wasm",
    wasmExec: "/wasm/wasm_exec.def.js",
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
})

function dependencies(
    overrides: Partial<SchedulePreviewWorkerDependencies> = {},
): SchedulePreviewWorkerDependencies & { posted: unknown[] } {
    const posted: unknown[] = []
    return {
        posted,
        fetchManifest: vi.fn(async () => manifest),
        loadPreview: vi.fn(async () => () => JSON.stringify({
            ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC",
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
        { id: 7, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC" },
        { id: 8, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC" },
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
    let attempts = 0
    const deps = dependencies({
        fetchManifest: vi.fn(async () => {
            attempts++
            if (attempts === 1) throw new Error("manifest 404")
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
                : () => JSON.stringify({ ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC" })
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
    ]) {
        vi.stubGlobal("fetch", vi.fn(async () => ({
            ok: true, status: 200, json: async () => body,
        })))
        await expect(fetchWallcronManifest()).rejects.toThrow("malformed")
    }
})

function stubGoRuntime(register: () => void) {
    class FakeGo {
        importObject = {}
        async run() {
            register()
        }
    }
    globalThis.Go = FakeGo as unknown as typeof globalThis.Go
}

it("imports wasm_exec, streams the bundle and returns the registered preview", async () => {
    const preview = () => "{}"
    stubGoRuntime(() => {
        globalThis.chronoverseSchedulePreview = preview
    })
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    const instantiateStreaming = vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    const loaded = await loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 1",
    })
    expect(loaded).toBe(preview)
    expect(instantiateStreaming).toHaveBeenCalledOnce()
})

it("falls back to buffered instantiation when streaming fails", async () => {
    const preview = () => "{}"
    stubGoRuntime(() => {
        globalThis.chronoverseSchedulePreview = preview
    })
    const fetchMock = vi.fn(async () => ({
        ok: true, status: 200, arrayBuffer: async () => new ArrayBuffer(8),
    }))
    vi.stubGlobal("fetch", fetchMock)
    vi.spyOn(WebAssembly, "instantiateStreaming").mockRejectedValue(new Error("bad MIME"))
    const instantiate = vi.spyOn(WebAssembly, "instantiate")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as never)
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 2",
    })).resolves.toBe(preview)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(instantiate).toHaveBeenCalledOnce()
})

it("fails when the buffered fallback fetch also fails", async () => {
    stubGoRuntime(() => {})
    let fetches = 0
    vi.stubGlobal("fetch", vi.fn(async () => {
        fetches++
        return fetches === 1
            ? { ok: true, status: 200 }
            : { ok: false, status: 503 }
    }))
    vi.spyOn(WebAssembly, "instantiateStreaming").mockRejectedValue(new Error("bad MIME"))
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 7",
    })).rejects.toThrow("503")
})

it("waits for the preview to register", async () => {
    const preview = () => "{}"
    stubGoRuntime(() => {
        setTimeout(() => {
            globalThis.chronoverseSchedulePreview = preview
        }, 25)
    })
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 3",
    })).resolves.toBe(preview)
})

it("fails when the runtime, bundle or entrypoint is missing", async () => {
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 4",
    })).rejects.toThrow("runtime did not register")

    stubGoRuntime(() => {})
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: false, status: 503 })))
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 5",
    })).rejects.toThrow("503")

    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200 })))
    vi.spyOn(WebAssembly, "instantiateStreaming")
        .mockResolvedValue({ instance: {} as WebAssembly.Instance, module: {} as WebAssembly.Module } as WebAssembly.WebAssemblyInstantiatedSource)
    await expect(loadWallcronPreview({
        ...manifest,
        wasmExec: "data:text/javascript,export default 6",
    })).rejects.toThrow("did not register its entrypoint")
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
