import { afterEach, expect, it, vi } from "vitest"
import {
    createWallcronWorker,
    SchedulePreviewClient,
    sharedSchedulePreviewClient,
    type SchedulePreviewWorker,
} from "./schedule-preview-client"

class FakeWorker implements SchedulePreviewWorker {
    onmessage: SchedulePreviewWorker["onmessage"] = null
    onerror: SchedulePreviewWorker["onerror"] = null
    messages: unknown[] = []
    terminated = false

    postMessage(message: unknown) {
        this.messages.push(message)
    }

    terminate() {
        this.terminated = true
    }

    respond(data: unknown) {
        this.onmessage?.({ data } as MessageEvent)
    }

    fail() {
        this.onerror?.({ type: "error" } as ErrorEvent)
    }
}

const request = {
    expression: "0 9 * * *",
    timezone: "UTC",
    after: new Date("2026-01-01T00:00:00Z"),
}

afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
})

it("creates the module worker lazily and matches responses by id", async () => {
    const workers: FakeWorker[] = []
    const client = new SchedulePreviewClient(() => {
        const worker = new FakeWorker()
        workers.push(worker)
        return worker
    })
    expect(workers).toHaveLength(0)

    const first = client.preview(request)
    const second = client.preview({ ...request, expression: "0 0 30 2 *" })
    expect(workers).toHaveLength(1)
    expect(workers[0].messages).toEqual([
        { id: 1, expression: "0 9 * * *", timezone: "UTC", after: "2026-01-01T00:00:00.000Z" },
        { id: 2, expression: "0 0 30 2 *", timezone: "UTC", after: "2026-01-01T00:00:00.000Z" },
    ])

    // Responses may arrive out of order; each resolves its own request.
    workers[0].respond({ id: 2, ok: false, errorKind: "no_occurrence", message: "never" })
    workers[0].respond({ id: 1, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
    await expect(first).resolves.toEqual({
        ok: true, next: new Date("2026-01-01T09:00:00Z"), timezone: "UTC", nextOffsetSeconds: 0,
    })
    await expect(second).resolves.toEqual({
        ok: false, errorKind: "no_occurrence", message: "never",
    })
    client.dispose()
    expect(workers[0].terminated).toBe(true)
})

it("ignores malformed and unknown-id messages, rejects malformed results", async () => {
    const worker = new FakeWorker()
    const client = new SchedulePreviewClient(() => worker)
    const malformedDate = client.preview(request)
    worker.respond(null)
    worker.respond("noise")
    worker.respond({ id: "1", ok: true })
    worker.respond({ id: 99, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
    worker.respond({ id: 1, ok: true, next: "not a date", timezone: "UTC", nextOffsetSeconds: 0 })
    await expect(malformedDate).rejects.toThrow("malformed response")

    const malformedShape = client.preview(request)
    worker.respond({ id: 2, ok: "yes" })
    await expect(malformedShape).rejects.toThrow("malformed response")

    // A success without a plausible UTC offset cannot be rendered
    // without falling back to the browser's Intl rules, so it is
    // malformed like any other out-of-contract success.
    let id = 3
    for (const nextOffsetSeconds of [undefined, "0", 1.5, 25 * 3600, Number.NaN]) {
        const malformedOffset = client.preview(request)
        worker.respond({
            id: id++, ok: true, next: "2026-01-01T09:00:00Z",
            timezone: "UTC", nextOffsetSeconds,
        })
        await expect(malformedOffset).rejects.toThrow("malformed response")
    }
    client.dispose()
})

it("terminates the worker on unavailable and retries in a fresh worker", async () => {
    const workers: FakeWorker[] = []
    const client = new SchedulePreviewClient(() => {
        const worker = new FakeWorker()
        workers.push(worker)
        return worker
    })
    const failed = client.preview(request)
    const concurrent = client.preview(request)
    const concurrentAssertion = expect(concurrent).rejects.toThrow("unavailable")
    workers[0].respond({
        id: 1, ok: false, errorKind: "unavailable",
        message: "Schedule preview is unavailable",
    })
    await expect(failed).resolves.toEqual({
        ok: false, errorKind: "unavailable",
        message: "Schedule preview is unavailable",
    })
    // The broken worker is retired, not reused: its module map holds
    // the failed import and its Go instance cannot be stopped. The
    // concurrent request pending on it is rejected rather than left
    // waiting for a terminated worker.
    expect(workers[0].terminated).toBe(true)
    await concurrentAssertion

    const retried = client.preview(request)
    expect(workers).toHaveLength(2)
    workers[1].respond({ id: 3, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
    await expect(retried).resolves.toMatchObject({ ok: true })
    expect(workers[1].terminated).toBe(false)
    client.dispose()
})

it("ignores messages and errors from a stale worker", async () => {
    const workers: FakeWorker[] = []
    const client = new SchedulePreviewClient(() => {
        const worker = new FakeWorker()
        workers.push(worker)
        return worker
    })
    const failed = client.preview(request)
    workers[0].respond({
        id: 1, ok: false, errorKind: "unavailable",
        message: "Schedule preview is unavailable",
    })
    await expect(failed).resolves.toMatchObject({ ok: false })

    const current = client.preview(request)
    expect(workers).toHaveLength(2)
    // The terminated worker delivers a queued success for the new
    // request's id and then an error: neither may touch the
    // replacement worker's pending request.
    workers[0].respond({ id: 2, ok: true, next: "2026-01-01T10:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
    workers[0].fail()
    expect(workers[1].terminated).toBe(false)
    workers[1].respond({ id: 2, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
    await expect(current).resolves.toEqual({
        ok: true, next: new Date("2026-01-01T09:00:00Z"), timezone: "UTC", nextOffsetSeconds: 0,
    })
    client.dispose()
})

it("terminates the worker on a malformed or unclassified response", async () => {
    const workers: FakeWorker[] = []
    const client = new SchedulePreviewClient(() => {
        const worker = new FakeWorker()
        workers.push(worker)
        return worker
    })
    const malformed = client.preview(request)
    workers[0].respond({ id: 1, ok: false, errorKind: "mystery", message: "?" })
    await expect(malformed).rejects.toThrow("malformed response")
    expect(workers[0].terminated).toBe(true)

    const emptyMessage = client.preview(request)
    expect(workers).toHaveLength(2)
    workers[1].respond({ id: 2, ok: false, errorKind: "invalid_expression", message: " " })
    await expect(emptyMessage).rejects.toThrow("malformed response")
    expect(workers[1].terminated).toBe(true)
    client.dispose()
})

it("rejects when the worker cannot start", async () => {
    const throwing = new SchedulePreviewClient(() => {
        throw new Error("no workers here")
    })
    await expect(throwing.preview(request)).rejects.toThrow("no workers here")

    const throwingValue = new SchedulePreviewClient(() => {
        throw "nope"
    })
    await expect(throwingValue.preview(request)).rejects.toThrow("could not start")
})

it("terminates and retries with a fresh worker after a worker error", async () => {
    const workers: FakeWorker[] = []
    const client = new SchedulePreviewClient(() => {
        const worker = new FakeWorker()
        workers.push(worker)
        return worker
    })
    const failed = client.preview(request)
    workers[0].fail()
    await expect(failed).rejects.toThrow("worker failed")
    expect(workers[0].terminated).toBe(true)

    const retried = client.preview(request)
    expect(workers).toHaveLength(2)
    workers[1].respond({ id: 2, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
    await expect(retried).resolves.toMatchObject({ ok: true })
    client.dispose()
})

it("times out, terminates the worker and rejects pending requests", async () => {
    vi.useFakeTimers()
    const worker = new FakeWorker()
    const client = new SchedulePreviewClient(() => worker, 1000)
    const pending = client.preview(request)
    const assertion = expect(pending).rejects.toThrow("timed out")
    await vi.advanceTimersByTimeAsync(1000)
    await assertion
    expect(worker.terminated).toBe(true)
})

it("dispose rejects pending requests and is safe without a worker", async () => {
    const worker = new FakeWorker()
    const client = new SchedulePreviewClient(() => worker)
    const pending = client.preview(request)
    client.dispose()
    await expect(pending).rejects.toThrow("disposed")
    expect(worker.terminated).toBe(true)
    client.dispose()
})

it("constructs the wallcron module worker", () => {
    const constructed: { url: URL; options: unknown }[] = []
    class StubWorker {
        constructor(url: URL, options: unknown) {
            constructed.push({ url, options })
        }
    }
    vi.stubGlobal("Worker", StubWorker)
    expect(createWallcronWorker()).toBeInstanceOf(StubWorker)
    expect(constructed[0].url.pathname).toContain("wallcron.worker")
    expect(constructed[0].options).toEqual({ type: "module" })
})

it("shares one client without starting its worker", () => {
    expect(sharedSchedulePreviewClient()).toBe(sharedSchedulePreviewClient())
})

it("cleans up when sending a request throws synchronously", async () => {
    vi.useFakeTimers()
    const worker = new FakeWorker()
    let sends = 0
    worker.postMessage = (message: unknown) => {
        sends++
        if (sends === 1) throw new Error("could not clone")
        worker.messages.push(message)
    }
    const client = new SchedulePreviewClient(() => worker, 1000)
    await expect(client.preview(request)).rejects.toThrow("could not clone")
    // The healthy worker is not terminated, and no pending entry
    // or timer survives to terminate it later.
    expect(worker.terminated).toBe(false)
    await vi.advanceTimersByTimeAsync(5000)
    expect(worker.terminated).toBe(false)
    const next = client.preview(request)
    worker.respond({ id: 2, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC", nextOffsetSeconds: 0 })
    await expect(next).resolves.toMatchObject({ ok: true })
    // An unserializable request rejects before anything registers.
    await expect(client.preview({ ...request, after: new Date(Number.NaN) }))
        .rejects.toThrow()
    expect(worker.terminated).toBe(false)
    client.dispose()
})

it("wraps non-Error serialization and send failures", async () => {
    vi.useFakeTimers()
    const worker = new FakeWorker()
    const client = new SchedulePreviewClient(() => worker, 1000)

    vi.stubGlobal("structuredClone", () => {
        throw "nope"
    })
    await expect(client.preview(request))
        .rejects.toThrow("could not be serialized")
    expect(worker.messages).toHaveLength(0)
    expect(worker.terminated).toBe(false)
    vi.unstubAllGlobals()

    worker.postMessage = () => {
        throw "nope"
    }
    await expect(client.preview(request))
        .rejects.toThrow("could not be sent")
    expect(worker.terminated).toBe(false)
    await vi.advanceTimersByTimeAsync(5000)
    expect(worker.terminated).toBe(false)
    client.dispose()
})
