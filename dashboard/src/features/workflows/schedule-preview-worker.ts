/**
 * The schedule preview worker's message handling, kept apart from
 * the worker entrypoint (wallcron.worker.ts) so tests can drive it
 * with fakes. The first request lazy-loads the bundle: the manifest
 * at /wasm/manifest.json names the content-hashed WebAssembly binary
 * and the matching wasm_exec.js, both generated at dashboard build
 * time from the wallcron version in go.mod. A failed load is not
 * cached, so the next request retries; every failure answers as a
 * classified unavailable response instead of leaving the form
 * waiting, and the form treats it as advisory. The client
 * terminates the worker on an unavailable answer, so a retry starts
 * in a fresh worker: a failed module import stays in the old
 * worker's module map, and a started Go instance cannot be stopped
 * from inside the worker, so neither is reused. For the same
 * reason this worker starts at most one Go instance in its life:
 * registration is a bare global with no instance identity, so a
 * superseded instance registering late, during a retry's poll,
 * would be indistinguishable from the retry's own entrypoint and
 * could be cached while the retry's instance leaks. A load after
 * an instance has started therefore fails at once, and the retry
 * happens in the fresh worker the client starts after terminating
 * this one. A load that fails before any instance starts (manifest,
 * import, fetch or instantiation) may still retry here.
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

/**
 * The manifest exactly as the build script generates it: a
 * wallcron module version and the two content-hashed asset names
 * under /wasm/, each hash the first 16 hex digits of the asset's
 * SHA-256. Anything else is malformed rather than repaired: a
 * relative path would resolve against the worker script URL, a
 * protocol-relative or absolute URL would load the bundle from
 * another origin, and padding, a query, a fragment or an
 * unhashed or differently hashed name would change which asset
 * the immutable cache policy and the import cache-bust see.
 */
const manifestWasmPath = /^\/wasm\/wallcron\.[0-9a-f]{16}\.wasm$/
const manifestWasmExecPath = /^\/wasm\/wasm_exec\.[0-9a-f]{16}\.js$/
const manifestVersion = /^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/

function isManifestAssetPath(value: unknown, shape: RegExp): value is string {
    return typeof value === "string" && shape.test(value)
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
        || !manifestVersion.test(manifest.wallcronVersion)
        || !isManifestAssetPath(manifest.wasm, manifestWasmPath)
        || !isManifestAssetPath(manifest.wasmExec, manifestWasmExecPath)) {
        throw new Error("Schedule preview manifest is malformed")
    }
    return manifest as WallcronManifest
}

// Counts load attempts in this worker so each wasm_exec.js import
// gets a distinct URL. A module map caches a failed import under its
// URL, so re-importing the same URL after a transient failure would
// replay the failure without touching the network; the query makes
// every attempt a fresh module. The asset itself stays
// content-hashed and immutably cached: the query only changes the
// module identity, not the bytes served.
let loadAttempts = 0

// One Go instance per worker, ever (see the header): once an
// attempt reaches go.run, no later load in this worker may start
// another, and no load may run concurrently with one in flight,
// since either could register into the other's poll. The handler
// already shares one load across concurrent requests; these guards
// make the loader itself safe to call again after a failure.
let instanceStarted = false
let loadInFlight = false

function wasmExecImportUrl(wasmExec: string): string {
    loadAttempts++
    // Only path and http(s) URLs take a query; anything else (a data
    // URL in tests) is imported as given.
    if (!wasmExec.startsWith("/") && !/^https?:\/\//.test(wasmExec)) {
        return wasmExec
    }
    const separator = wasmExec.includes("?") ? "&" : "?"
    return `${wasmExec}${separator}attempt=${loadAttempts}`
}

export async function loadWallcronPreview(
    manifest: WallcronManifest,
): Promise<SchedulePreviewFunction> {
    if (instanceStarted) {
        throw new Error(
            "Schedule preview bundle already started in this worker; "
            + "the worker must be terminated before retrying",
        )
    }
    if (loadInFlight) {
        throw new Error("Schedule preview bundle load already in flight in this worker")
    }
    loadInFlight = true
    // Drop registrations from an earlier attempt first: a stale
    // globalThis.Go could belong to a different toolchain than the
    // binary being loaded, and a stale preview function would let
    // the registration poll below return an entrypoint from a dead
    // or superseded instance instead of this load's. No instance
    // has started yet at this point, so nothing can register late
    // into this attempt's poll.
    delete globalThis.Go
    delete globalThis.chronoverseSchedulePreview
    try {
        return await loadWallcronPreviewAttempt(manifest)
    } catch (error) {
        // A failed attempt may have registered globals before
        // failing; do not leave them behind. A started instance, if
        // any, may still register after this cleanup, which is why
        // instanceStarted stays set: the client terminating this
        // worker on the unavailable answer is what reclaims it.
        delete globalThis.Go
        delete globalThis.chronoverseSchedulePreview
        throw error
    } finally {
        loadInFlight = false
    }
}

async function loadWallcronPreviewAttempt(
    manifest: WallcronManifest,
): Promise<SchedulePreviewFunction> {
    // wasm_exec.js is a classic script that registers globalThis.Go;
    // importing it as a module runs that registration as a side
    // effect. It is served same-origin and hashed, and the ignore
    // comments keep the bundler from trying to resolve the runtime
    // URL at build time.
    await import(/* webpackIgnore: true */ /* turbopackIgnore: true */ wasmExecImportUrl(manifest.wasmExec))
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
    // exit promise is deliberately not awaited. It is still
    // observed: an exit or rejection before registration fails this
    // load at once instead of polling to the timeout, and an exit
    // after registration is handled here rather than surfacing as
    // an unhandled rejection in the worker (the next preview call
    // then fails, answers unavailable, and the client terminates
    // the worker).
    let runFailure: Error | null = null
    // From here the instance may register at any later moment, even
    // after this attempt fails or times out, so this worker never
    // starts another one (see instanceStarted).
    instanceStarted = true
    void go.run(instance).then(
        () => {
            runFailure = new Error("Schedule preview bundle exited before registering its entrypoint")
        },
        (error: unknown) => {
            runFailure = error instanceof Error
                ? error
                : new Error("Schedule preview bundle failed to run")
        },
    )
    for (let attempt = 0; attempt < 50; attempt++) {
        if (typeof globalThis.chronoverseSchedulePreview === "function") {
            return globalThis.chronoverseSchedulePreview
        }
        if (runFailure) throw runFailure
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
    let loadedPreview: SchedulePreviewFunction | null = null
    const load = (): Promise<SchedulePreviewFunction> => {
        if (previewPromise) return previewPromise
        // Concurrent requests share this one load, so only one load
        // is ever in flight: a new load can start only after this
        // one fails (cleared here, in a reaction registered before
        // any waiting handler resumes) or after its preview fails
        // (identity-guarded in the handler below, so concurrent
        // failures cannot clear a newer load another request
        // already started and leak the instance it is loading).
        const attempt = () => dependencies.fetchManifest()
            .then((manifest) => dependencies.loadPreview(manifest))
        previewPromise = attempt()
            // One retry with a freshly fetched manifest, for the
            // rolling-deploy window where the manifest and its
            // assets come from different dashboard generations
            // (see the header). A load that already started a Go
            // instance fails the retry at once in the real loader,
            // and the client terminating this worker on the
            // unavailable answer is what reclaims that instance.
            .catch(() => attempt())
            .then((preview) => {
                loadedPreview = preview
                return preview
            })
            .catch((error: unknown) => {
                previewPromise = null
                loadedPreview = null
                throw error
            })
        return previewPromise
    }
    return async (event) => {
        const request = parseWorkerRequest(event.data)
        if (!request) return
        let previewUsed: SchedulePreviewFunction | null = null
        try {
            const preview = await load()
            previewUsed = preview
            const response = JSON.parse(preview(JSON.stringify({
                expression: request.expression,
                timezone: request.timezone,
                after: request.after,
            }))) as Record<string, unknown>
            if (typeof response.ok !== "boolean") {
                throw new Error("Schedule preview returned a malformed response")
            }
            // The id is assigned after the spread: a bridge
            // response carrying its own id must not reroute the
            // answer to a different pending request.
            dependencies.postMessage({ ...response, id: request.id })
        } catch {
            // Do not cache a failed load or a trapped bundle: the
            // next request retries the load, so one failure does
            // not make the preview unavailable for the rest of the
            // page session. With the real loader a retry after an
            // instance has started answers unavailable again until
            // the client terminates this worker, and the retry that
            // can succeed runs in its replacement. Only the load
            // this request actually used is dropped.
            if (previewUsed && loadedPreview === previewUsed) {
                loadedPreview = null
                previewPromise = null
            }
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
