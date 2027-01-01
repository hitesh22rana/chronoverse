// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import type {
    SchedulePreviewClient,
    SchedulePreviewRequest,
    SchedulePreviewResult,
} from "./schedule-preview-client"
import { useSchedulePreview } from "./use-schedule-preview"

const after = new Date("2026-01-01T00:00:00Z")

interface PreviewFunction {
    (_request: SchedulePreviewRequest): Promise<SchedulePreviewResult>
}

interface ResultResolver {
    (_result: SchedulePreviewResult): void
}

interface ErrorRejecter {
    (_error: Error): void
}

function fakeClient(preview: PreviewFunction) {
    return { preview: vi.fn(preview) } as unknown as SchedulePreviewClient & {
        preview: ReturnType<typeof vi.fn>
    }
}

afterEach(() => {
    vi.useRealTimers()
})

it("is idle without an expression and never calls the client", async () => {
    vi.useFakeTimers()
    const client = fakeClient(async () => ({ ok: true, next: after, timezone: "UTC", nextOffsetSeconds: 0 }))
    const { result, rerender } = renderHook(
        ({ expression }: { expression: string | null }) =>
            useSchedulePreview(expression, "UTC", after, client),
        { initialProps: { expression: null as string | null } },
    )
    expect(result.current).toEqual({ status: "idle" })
    await act(async () => {
        await vi.advanceTimersByTimeAsync(1000)
    })
    expect(client.preview).not.toHaveBeenCalled()

    // Clearing a previewable expression returns to idle.
    rerender({ expression: "0 9 * * *" })
    expect(result.current).toEqual({ status: "loading" })
    rerender({ expression: null })
    expect(result.current).toEqual({ status: "idle" })
})

it("debounces, then reports the next occurrence", async () => {
    vi.useFakeTimers()
    const client = fakeClient(async () => ({
        ok: true, next: new Date("2026-01-01T09:00:00Z"), timezone: "UTC", nextOffsetSeconds: 0,
    }))
    const { result } = renderHook(() => useSchedulePreview("0 9 * * *", "UTC", after, client))
    expect(result.current).toEqual({ status: "loading" })
    await act(async () => {
        await vi.advanceTimersByTimeAsync(149)
    })
    expect(client.preview).not.toHaveBeenCalled()
    await act(async () => {
        await vi.advanceTimersByTimeAsync(1)
    })
    expect(client.preview).toHaveBeenCalledWith({
        expression: "0 9 * * *", timezone: "UTC", after,
    })
    expect(result.current).toEqual({
        status: "success", next: new Date("2026-01-01T09:00:00Z"), timezone: "UTC", nextOffsetSeconds: 0,
    })
})

it("reports a classified preview error", async () => {
    vi.useFakeTimers()
    const client = fakeClient(async () => ({
        ok: false, errorKind: "no_occurrence", message: "never",
    }))
    const { result } = renderHook(
        () => useSchedulePreview("0 0 30 2 *", "UTC", after, client),
    )
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(result.current).toEqual({
        status: "error", errorKind: "no_occurrence", message: "never",
    })
})

it("reports a worker failure as unavailable", async () => {
    vi.useFakeTimers()
    const client = fakeClient(async () => {
        throw new Error("worker died")
    })
    const { result } = renderHook(() => useSchedulePreview("0 9 * * *", "UTC", after, client))
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(result.current).toEqual({
        status: "error", errorKind: "unavailable", message: "Schedule preview is unavailable",
    })
})

it("discards a stale response for superseded inputs", async () => {
    vi.useFakeTimers()
    const resolvers: ResultResolver[] = []
    const client = fakeClient(
        () => new Promise<SchedulePreviewResult>((resolve) => resolvers.push(resolve)),
    )
    const { result, rerender } = renderHook(
        ({ expression }: { expression: string }) =>
            useSchedulePreview(expression, "UTC", after, client),
        { initialProps: { expression: "0 9 * * *" } },
    )
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    rerender({ expression: "0 10 * * *" })
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(resolvers).toHaveLength(2)

    // The newer answer lands first, then the stale one: it must not
    // overwrite the current preview.
    await act(async () => {
        resolvers[1]({ ok: true, next: new Date("2026-01-01T10:00:00Z"), timezone: "UTC", nextOffsetSeconds: 0 })
    })
    expect(result.current).toMatchObject({ status: "success", next: new Date("2026-01-01T10:00:00Z") })
    await act(async () => {
        resolvers[0]({ ok: true, next: new Date("2026-01-01T09:00:00Z"), timezone: "UTC", nextOffsetSeconds: 0 })
    })
    expect(result.current).toMatchObject({ status: "success", next: new Date("2026-01-01T10:00:00Z") })
})

it("discards a stale failure and clears the debounce on unmount", async () => {
    vi.useFakeTimers()
    const rejecters: ErrorRejecter[] = []
    const client = fakeClient(
        () => new Promise<SchedulePreviewResult>((_resolve, reject) => rejecters.push(reject)),
    )
    const { result, rerender, unmount } = renderHook(
        ({ expression }: { expression: string }) =>
            useSchedulePreview(expression, "UTC", after, client),
        { initialProps: { expression: "0 9 * * *" } },
    )
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    rerender({ expression: "0 10 * * *" })
    await act(async () => {
        rejecters[0](new Error("stale failure"))
    })
    expect(result.current).toEqual({ status: "loading" })
    unmount()
    await act(async () => {
        await vi.advanceTimersByTimeAsync(1000)
    })
    // The debounced second request was cleared by unmount.
    expect(client.preview).toHaveBeenCalledOnce()
})

it("keeps the settled preview across a minute tick for the same inputs", async () => {
    vi.useFakeTimers()
    let calls = 0
    const client = fakeClient(async () => {
        calls++
        return {
            ok: true as const,
            next: new Date(calls === 1 ? "2026-01-01T09:00:00Z" : "2026-01-01T10:00:00Z"),
            timezone: "UTC",
            nextOffsetSeconds: 0,
        }
    })
    const { result, rerender } = renderHook(
        ({ after: tick, expression }: { after: Date; expression: string }) =>
            useSchedulePreview(expression, "UTC", tick, client),
        { initialProps: { after, expression: "0 9 * * *" } },
    )
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(result.current).toMatchObject({
        status: "success", next: new Date("2026-01-01T09:00:00Z"),
    })

    // The minute tick refreshes the same expression and timezone:
    // the settled result stays on screen instead of flashing the
    // loading state, then the refreshed result replaces it.
    rerender({ after: new Date("2026-01-01T00:01:00Z"), expression: "0 9 * * *" })
    expect(result.current).toMatchObject({
        status: "success", next: new Date("2026-01-01T09:00:00Z"),
    })
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(result.current).toMatchObject({
        status: "success", next: new Date("2026-01-01T10:00:00Z"),
    })
    expect(client.preview).toHaveBeenCalledTimes(2)

    // A changed expression is a different preview: loading again.
    rerender({ after: new Date("2026-01-01T00:01:00Z"), expression: "0 10 * * *" })
    expect(result.current).toEqual({ status: "loading" })
})

it("clears the settled preview across an idle gap", async () => {
    vi.useFakeTimers()
    let calls = 0
    const client = fakeClient(async () => {
        calls++
        return {
            ok: true as const,
            next: new Date(calls === 1 ? "2026-01-01T09:00:00Z" : "2026-01-01T10:00:00Z"),
            timezone: "UTC",
            nextOffsetSeconds: 0,
        }
    })
    const { result, rerender } = renderHook(
        ({ after: tick, expression }: { after: Date; expression: string | null }) =>
            useSchedulePreview(expression, "UTC", tick, client),
        { initialProps: { after, expression: "0 9 * * *" as string | null } },
    )
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(result.current).toMatchObject({
        status: "success", next: new Date("2026-01-01T09:00:00Z"),
    })

    // The expression goes invalid (idle), then the same expression
    // is re-entered later: the pre-gap settled result must not
    // come back while the fresh preview loads, even though its
    // occurrence is still in the future.
    rerender({ after: new Date("2026-01-01T02:00:00Z"), expression: null })
    expect(result.current).toEqual({ status: "idle" })
    rerender({ after: new Date("2026-01-01T02:00:00Z"), expression: "0 9 * * *" })
    expect(result.current).toEqual({ status: "loading" })
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(result.current).toMatchObject({
        status: "success", next: new Date("2026-01-01T10:00:00Z"),
    })
    expect(client.preview).toHaveBeenCalledTimes(2)
})

it("expires a settled success once its occurrence is no longer next", async () => {
    vi.useFakeTimers()
    let calls = 0
    const client = fakeClient(async () => {
        calls++
        return {
            ok: true as const,
            next: new Date(calls === 1 ? "2026-01-01T09:00:00Z" : "2026-01-02T09:00:00Z"),
            timezone: "UTC",
            nextOffsetSeconds: 0,
        }
    })
    const { result, rerender } = renderHook(
        ({ after: tick }: { after: Date }) =>
            useSchedulePreview("0 9 * * *", "UTC", tick, client),
        { initialProps: { after } },
    )
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(result.current).toMatchObject({
        status: "success", next: new Date("2026-01-01T09:00:00Z"),
    })

    // The requested instant reaches the settled occurrence (a
    // suspended tab waking up, for example): it is not the next
    // occurrence any more, so loading shows until the refresh
    // lands instead of the passed occurrence.
    rerender({ after: new Date("2026-01-01T09:00:00Z") })
    expect(result.current).toEqual({ status: "loading" })
    await act(async () => {
        await vi.advanceTimersByTimeAsync(150)
    })
    expect(result.current).toMatchObject({
        status: "success", next: new Date("2026-01-02T09:00:00Z"),
    })
})
