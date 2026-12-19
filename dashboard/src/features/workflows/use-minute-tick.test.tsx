// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react"
import { expect, it, vi } from "vitest"

import { useMinuteTick } from "./use-minute-tick"

it("clears its pending tick on unmount", () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date("2026-01-01T00:00:30Z"))
    try {
        const { result, unmount } = renderHook(() => useMinuteTick())
        expect(result.current.toISOString()).toBe("2026-01-01T00:00:30.000Z")
        expect(vi.getTimerCount()).toBe(1)

        // Cross the minute boundary: the tick refreshes the time and
        // schedules the following one, which is the timeout unmount
        // then has to clear.
        act(() => {
            vi.advanceTimersByTime(30_050)
        })
        expect(result.current.toISOString()).toBe("2026-01-01T00:01:00.050Z")
        expect(vi.getTimerCount()).toBe(1)

        unmount()
        expect(vi.getTimerCount()).toBe(0)

        // Nothing fires or reschedules after unmount.
        act(() => {
            vi.advanceTimersByTime(5 * 60_000)
        })
        expect(vi.getTimerCount()).toBe(0)
    } finally {
        vi.useRealTimers()
    }
})
