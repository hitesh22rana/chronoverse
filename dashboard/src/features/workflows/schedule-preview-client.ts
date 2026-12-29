/**
 * Client for the schedule preview worker. The worker lazy-loads the
 * wallcron WebAssembly bundle (the same schedule engine and version
 * the server runs, compiled from go.mod) on first use, so the
 * download and instantiation happen off the main thread and only
 * when a schedule form first previews. Requests are matched to
 * responses by id; a worker error or a timeout terminates the worker
 * and rejects every pending request, and the next preview starts a
 * fresh worker, so a failed load is retried rather than cached as a
 * permanent failure. Preview failure is advisory: callers show the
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
    | { ok: true; next: Date; timezone: string }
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
        return new Promise<SchedulePreviewResult>((resolve, reject) => {
            const timer = setTimeout(() => {
                this.failAll(new Error("Schedule preview timed out"))
            }, this.timeoutMs)
            this.pending.set(id, { resolve, reject, timer })
            worker.postMessage({
                id,
                expression: request.expression,
                timezone: request.timezone,
                after: request.after.toISOString(),
            })
        })
    }

    /** Terminates the worker and rejects every pending request. */
    dispose(): void {
        this.failAll(new Error("Schedule preview client disposed"))
    }

    private ensureWorker(): SchedulePreviewWorker {
        if (!this.worker) {
            const worker = this.createWorker()
            worker.onmessage = (event) => this.handleMessage(event.data)
            worker.onerror = () => this.failAll(new Error("Schedule preview worker failed"))
            this.worker = worker
        }
        return this.worker
    }

    private handleMessage(data: unknown): void {
        if (!data || typeof data !== "object") return
        const response = data as Record<string, unknown>
        if (typeof response.id !== "number") return
        const pending = this.pending.get(response.id)
        if (!pending) return
        this.pending.delete(response.id)
        clearTimeout(pending.timer)
        const result = parsePreviewResult(response)
        if (result) {
            pending.resolve(result)
        } else {
            pending.reject(new Error("Schedule preview returned a malformed response"))
        }
    }

    private failAll(error: Error): void {
        const worker = this.worker
        this.worker = null
        worker?.terminate()
        for (const pending of this.pending.values()) {
            clearTimeout(pending.timer)
            pending.reject(error)
        }
        this.pending.clear()
    }
}

function parsePreviewResult(response: Record<string, unknown>): SchedulePreviewResult | null {
    if (response.ok === true
        && typeof response.next === "string"
        && typeof response.timezone === "string") {
        const next = new Date(response.next)
        return Number.isNaN(next.getTime())
            ? null
            : { ok: true, next, timezone: response.timezone }
    }
    if (response.ok === false
        && typeof response.errorKind === "string"
        && typeof response.message === "string") {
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
