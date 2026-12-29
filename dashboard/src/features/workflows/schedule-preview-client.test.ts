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
    workers[0].respond({ id: 1, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC" })
    await expect(first).resolves.toEqual({
        ok: true, next: new Date("2026-01-01T09:00:00Z"), timezone: "UTC",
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
    worker.respond({ id: 99, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC" })
    worker.respond({ id: 1, ok: true, next: "not a date", timezone: "UTC" })
    await expect(malformedDate).rejects.toThrow("malformed response")

    const malformedShape = client.preview(request)
    worker.respond({ id: 2, ok: "yes" })
    await expect(malformedShape).rejects.toThrow("malformed response")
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
    workers[1].respond({ id: 2, ok: true, next: "2026-01-01T09:00:00Z", timezone: "UTC" })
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
