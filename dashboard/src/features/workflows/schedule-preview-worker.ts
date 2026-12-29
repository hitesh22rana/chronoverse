/**
 * The schedule preview worker's message handling, kept apart from
 * the worker entrypoint (wallcron.worker.ts) so tests can drive it
 * with fakes. The first request lazy-loads the bundle: the manifest
 * at /wasm/manifest.json names the content-hashed WebAssembly binary
 * and the matching wasm_exec.js, both generated at dashboard build
 * time from the wallcron version in go.mod. A failed load is not
 * cached, so the next request retries; every failure answers as a
 * classified unavailable response instead of leaving the form
 * waiting, and the form treats it as advisory.
 */

export type WallcronManifest = {
    wallcronVersion: string
    wasm: string
    wasmExec: string
}

export interface SchedulePreviewFunction {
    (_payload: string): string
}

export interface SchedulePreviewWorkerScope {
    onmessage: ((_event: MessageEvent) => void) | null
    postMessage(_message: unknown): void
}

export interface SchedulePreviewWorkerDependencies {
    fetchManifest(): Promise<WallcronManifest>
    loadPreview(_manifest: WallcronManifest): Promise<SchedulePreviewFunction>
    postMessage(_message: unknown): void
}

type WorkerRequest = {
    id: number
    expression: string
    timezone: string
    after: string
}

declare global {
    var Go: (new () => {
        importObject: WebAssembly.Imports
        run(_instance: WebAssembly.Instance): Promise<void>
    }) | undefined
    var chronoverseSchedulePreview: SchedulePreviewFunction | undefined
}

export async function fetchWallcronManifest(): Promise<WallcronManifest> {
    // The manifest name is stable while the assets it names are
    // content-hashed, so it must revalidate: a cached manifest from
    // an earlier deploy would name assets that no longer exist.
    const response = await fetch("/wasm/manifest.json", { cache: "no-cache" })
    if (!response.ok) {
        throw new Error(`Schedule preview manifest failed to load (${response.status})`)
    }
    const manifest = await response.json() as Partial<WallcronManifest>
    if (typeof manifest.wallcronVersion !== "string"
        || typeof manifest.wasm !== "string"
        || typeof manifest.wasmExec !== "string") {
        throw new Error("Schedule preview manifest is malformed")
    }
    return manifest as WallcronManifest
}

export async function loadWallcronPreview(
    manifest: WallcronManifest,
): Promise<SchedulePreviewFunction> {
    // wasm_exec.js is a classic script that registers globalThis.Go;
    // importing it as a module runs that registration as a side
    // effect. It is served same-origin and hashed, and the ignore
    // comments keep the bundler from trying to resolve the runtime
    // URL at build time.
    await import(/* webpackIgnore: true */ /* turbopackIgnore: true */ manifest.wasmExec)
    if (!globalThis.Go) {
        throw new Error("Schedule preview runtime did not register")
    }
    const go = new globalThis.Go()
    const response = await fetch(manifest.wasm)
    if (!response.ok) {
        throw new Error(`Schedule preview bundle failed to load (${response.status})`)
    }
    let instance: WebAssembly.Instance
    try {
        instance = (await WebAssembly.instantiateStreaming(response, go.importObject)).instance
    } catch {
        // Streaming compilation needs the application/wasm MIME type;
        // fall back to buffering so a misconfigured static host still
        // previews instead of failing every schedule form.
        const retry = await fetch(manifest.wasm)
        if (!retry.ok) {
            throw new Error(`Schedule preview bundle failed to load (${retry.status})`)
        }
        instance = (await WebAssembly.instantiate(
            await retry.arrayBuffer(), go.importObject,
        )).instance
    }
    // The Go program registers chronoverseSchedulePreview and then
    // blocks forever, as it must to keep the callback alive; its
    // exit promise is deliberately not awaited.
    void go.run(instance)
    for (let attempt = 0; attempt < 50; attempt++) {
        if (typeof globalThis.chronoverseSchedulePreview === "function") {
            return globalThis.chronoverseSchedulePreview
        }
        await new Promise((resolve) => setTimeout(resolve, 10))
    }
    throw new Error("Schedule preview bundle did not register its entrypoint")
}

function parseWorkerRequest(data: unknown): WorkerRequest | null {
    if (!data || typeof data !== "object") return null
    const request = data as Record<string, unknown>
    if (typeof request.id !== "number"
        || typeof request.expression !== "string"
        || typeof request.timezone !== "string"
        || typeof request.after !== "string") {
        return null
    }
    return request as WorkerRequest
}

export interface SchedulePreviewMessageHandler {
    (_event: { data: unknown }): Promise<void>
}

export function createSchedulePreviewMessageHandler(
    dependencies: SchedulePreviewWorkerDependencies,
): SchedulePreviewMessageHandler {
    let previewPromise: Promise<SchedulePreviewFunction> | null = null
    const load = (): Promise<SchedulePreviewFunction> => {
        previewPromise ??= dependencies.fetchManifest()
            .then((manifest) => dependencies.loadPreview(manifest))
            .catch((error: unknown) => {
                previewPromise = null
                throw error
            })
        return previewPromise
    }
    return async (event) => {
        const request = parseWorkerRequest(event.data)
        if (!request) return
        try {
            const preview = await load()
            const response = JSON.parse(preview(JSON.stringify({
                expression: request.expression,
                timezone: request.timezone,
                after: request.after,
            }))) as Record<string, unknown>
            if (typeof response.ok !== "boolean") {
                throw new Error("Schedule preview returned a malformed response")
            }
            dependencies.postMessage({ id: request.id, ...response })
        } catch {
            // Do not cache a failed load or a trapped bundle: the
            // next request reloads, so one failure does not make the
            // preview unavailable for the rest of the page session.
            previewPromise = null
            dependencies.postMessage({
                id: request.id,
                ok: false,
                errorKind: "unavailable",
                message: "Schedule preview is unavailable",
            })
        }
    }
}

export function installSchedulePreviewWorker(
    scope: SchedulePreviewWorkerScope,
    dependencies: SchedulePreviewWorkerDependencies = {
        fetchManifest: fetchWallcronManifest,
        loadPreview: loadWallcronPreview,
        postMessage: (message) => scope.postMessage(message),
    },
): void {
    const handler = createSchedulePreviewMessageHandler(dependencies)
    scope.onmessage = (event) => {
        void handler(event)
    }
}
