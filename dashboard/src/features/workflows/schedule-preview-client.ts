/**
 * Client for the schedule preview worker. The worker lazy-loads the
 * wallcron WebAssembly bundle (the same schedule engine and version
 * the server runs, compiled from go.mod) on first use, so the
 * download and instantiation happen off the main thread and only
 * when a schedule form first previews. Requests are matched to
 * responses by id; a worker error, a timeout, a malformed response
 * or an unavailable answer terminates the worker, and the next
 * preview starts a fresh worker, so a failed load is retried rather
 * than cached as a permanent failure. Terminating on unavailable is
 * what reclaims a failed load: a rejected module import stays in
 * that worker's module map and a started Go instance cannot be
 * stopped from inside the worker, so reusing the worker would
 * replay the failure or leak instances on every retry. Preview
 * failure is advisory: callers show the
 * preview as unavailable and saving stays allowed, with the server
 * authoritative on save.
 */

export type SchedulePreviewErrorKind =
    | "invalid_request"
    | "invalid_expression"
    | "invalid_timezone"
    | "timezone_unavailable"
    | "no_occurrence"
    | "invalid"
    | "unavailable"

export type SchedulePreviewResult =
    | { ok: true; next: Date; nextOffsetSeconds: number; timezone: string }
    | { ok: false; errorKind: SchedulePreviewErrorKind; message: string }

export type SchedulePreviewRequest = {
    expression: string
    timezone: string
    after: Date
}

/** The slice of the Worker API the client uses, so tests can fake it. */
export interface SchedulePreviewWorker {
    postMessage(_message: unknown): void
    terminate(): void
    onmessage: ((_event: MessageEvent) => void) | null
    onerror: ((_event: ErrorEvent) => void) | null
}

type PendingRequest = {
    resolve(_result: SchedulePreviewResult): void
    reject(_error: Error): void
    timer: ReturnType<typeof setTimeout>
}

const previewTimeoutMs = 30_000

export function createWallcronWorker(): SchedulePreviewWorker {
    return new Worker(new URL("./wallcron.worker.ts", import.meta.url), {
        type: "module",
    }) as unknown as SchedulePreviewWorker
}

export class SchedulePreviewClient {
    private worker: SchedulePreviewWorker | null = null
    private nextId = 1
    private readonly pending = new Map<number, PendingRequest>()

    private readonly createWorker: () => SchedulePreviewWorker
    private readonly timeoutMs: number

    constructor(
        createWorker: () => SchedulePreviewWorker = createWallcronWorker,
        timeoutMs: number = previewTimeoutMs,
    ) {
        this.createWorker = createWorker
        this.timeoutMs = timeoutMs
    }

    preview(request: SchedulePreviewRequest): Promise<SchedulePreviewResult> {
        let worker: SchedulePreviewWorker
        try {
            worker = this.ensureWorker()
        } catch (error) {
            return Promise.reject(error instanceof Error ? error : new Error("Schedule preview worker could not start"))
        }
        const id = this.nextId++
        // Serialize before registering anything: building the
        // message can throw (an invalid after date), and a
        // synchronous postMessage failure must leave no pending
        // entry or timer behind and must not terminate a healthy
        // worker through the timeout path.
        let message: unknown
        try {
            message = JSON.parse(JSON.stringify({
                id,
                expression: request.expression,
                timezone: request.timezone,
                after: request.after.toISOString(),
            })) as unknown
        } catch (error) {
            return Promise.reject(
                error instanceof Error ? error : new Error("Schedule preview request could not be serialized"),
            )
        }
        return new Promise<SchedulePreviewResult>((resolve, reject) => {
            const timer = setTimeout(() => {
                this.failAll(new Error("Schedule preview timed out"), worker)
            }, this.timeoutMs)
            this.pending.set(id, { resolve, reject, timer })
            try {
                worker.postMessage(message)
            } catch (error) {
                this.pending.delete(id)
                clearTimeout(timer)
                reject(error instanceof Error ? error : new Error("Schedule preview request could not be sent"))
            }
        })
    }

    /** Terminates the worker and rejects every pending request. */
    dispose(): void {
        this.failAll(new Error("Schedule preview client disposed"))
    }

    private ensureWorker(): SchedulePreviewWorker {
        if (!this.worker) {
            const worker = this.createWorker()
            // The closures capture this worker and every handler
            // checks identity: a terminated worker can still deliver
            // a queued message or error, and it must not resolve,
            // reject or terminate requests its replacement is
            // serving.
            worker.onmessage = (event) => this.handleMessage(worker, event.data)
            worker.onerror = () => this.failAll(
                new Error("Schedule preview worker failed"), worker,
            )
            this.worker = worker
        }
        return this.worker
    }

    private handleMessage(worker: SchedulePreviewWorker, data: unknown): void {
        if (this.worker !== worker) return
        if (!data || typeof data !== "object") return
        const response = data as Record<string, unknown>
        if (typeof response.id !== "number") return
        const pending = this.pending.get(response.id)
        if (!pending) return
        this.pending.delete(response.id)
        clearTimeout(pending.timer)
        const result = parsePreviewResult(response)
        if (!result) {
            pending.reject(new Error("Schedule preview returned a malformed response"))
            // A malformed answer means the bundle behind this worker
            // cannot be trusted; retire it like an unavailable one.
            this.retireWorker(worker)
            return
        }
        pending.resolve(result)
        if (!result.ok && result.errorKind === "unavailable") {
            // The load or bundle behind this worker failed. Retire
            // the worker so the next preview retries in a fresh one
            // instead of replaying a cached failed import or piling
            // up leaked Go instances; other pending requests are
            // rejected and their callers show the same advisory.
            this.retireWorker(worker)
        }
    }

    /**
     * Terminates the current worker and rejects every request still
     * pending on it. Callers have already identity-checked the
     * worker the answer came from.
     */
    private retireWorker(worker: SchedulePreviewWorker): void {
        this.worker = null
        worker.terminate()
        for (const pending of this.pending.values()) {
            clearTimeout(pending.timer)
            pending.reject(new Error("Schedule preview is unavailable"))
        }
        this.pending.clear()
    }

    private failAll(error: Error, worker?: SchedulePreviewWorker): void {
        // A stale worker's error or timeout must not fail requests
        // its replacement is serving.
        if (worker && this.worker !== worker) return
        const current = this.worker
        this.worker = null
        current?.terminate()
        for (const pending of this.pending.values()) {
            clearTimeout(pending.timer)
            pending.reject(error)
        }
        this.pending.clear()
    }
}

const previewErrorKinds: ReadonlySet<string> = new Set([
    "invalid_request",
    "invalid_expression",
    "invalid_timezone",
    "timezone_unavailable",
    "no_occurrence",
    "invalid",
    "unavailable",
])

function parsePreviewResult(response: Record<string, unknown>): SchedulePreviewResult | null {
    if (response.ok === true
        && typeof response.next === "string"
        && typeof response.timezone === "string"
        && response.timezone.trim()
        // The offset is the schedule zone's UTC offset at the
        // occurrence, from the preview's embedded timezone data.
        // Rendering from it keeps a browser with stale Intl rules
        // for a recognized zone from showing a different local
        // time, so a success without a plausible offset is
        // malformed, never rendered through Intl instead.
        && typeof response.nextOffsetSeconds === "number"
        && Number.isInteger(response.nextOffsetSeconds)
        && Math.abs(response.nextOffsetSeconds) <= 24 * 60 * 60) {
        const next = new Date(response.next)
        return Number.isNaN(next.getTime())
            ? null
            : {
                ok: true,
                next,
                nextOffsetSeconds: response.nextOffsetSeconds,
                timezone: response.timezone,
            }
    }
    if (response.ok === false
        && typeof response.errorKind === "string"
        && previewErrorKinds.has(response.errorKind)
        && typeof response.message === "string"
        && response.message.trim()) {
        return {
            ok: false,
            errorKind: response.errorKind as SchedulePreviewErrorKind,
            message: response.message,
        }
    }
    return null
}

let sharedClient: SchedulePreviewClient | null = null

/**
 * The shared client every schedule form uses, so the worker and its
 * WebAssembly bundle load once per page. Creating the client does
 * not start the worker; the first preview does.
 */
export function sharedSchedulePreviewClient(): SchedulePreviewClient {
    sharedClient ??= new SchedulePreviewClient()
    return sharedClient
}
