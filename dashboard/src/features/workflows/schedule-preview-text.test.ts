import { describe, expect, it } from "vitest"
import {
    cronScheduleNeverOccursMessage,
    cronScheduleOccurrenceWarningMessage,
    cronSchedulePreviewUnavailableMessage,
    cronScheduleRetainedTimezoneMessage,
} from "./cron-schedule"
import { schedulePreviewText, syncSchedulePreview } from "./schedule-preview-text"
import type { SchedulePreviewState } from "./use-schedule-preview"

describe("syncSchedulePreview", () => {
    it("shows nothing for a syntax or timezone error", () => {
        expect(syncSchedulePreview("not cron", "UTC", undefined).sync).toEqual({ kind: "none" })
        expect(syncSchedulePreview("0 9 * * *", "Not/AZone", undefined).sync).toEqual({ kind: "none" })
    })

    it("reports a calendar-impossible schedule without a request", () => {
        const { zone, sync } = syncSchedulePreview("0 0 30 2 *", "america/new_york", undefined)
        expect(zone).toBe("America/New_York")
        expect(sync).toEqual({ kind: "message", message: cronScheduleNeverOccursMessage("America/New_York") })
    })

    it("retains a stored zone outside the catalog without a request", () => {
        const { sync } = syncSchedulePreview("0 9 * * *", "Custom/Zone", "Custom/Zone")
        expect(sync).toEqual({ kind: "message", message: cronScheduleRetainedTimezoneMessage("Custom/Zone") })
    })

    it("requests a preview for a valid schedule", () => {
        expect(syncSchedulePreview("0 9 * * *", "UTC", undefined))
            .toEqual({ zone: "UTC", expression: "0 9 * * *", sync: { kind: "request" } })
    })

    it("normalizes whitespace exactly as submission does", () => {
        // A pasted byte-order mark or non-breaking space is trimmed
        // by the form schema on save; the preview must judge and
        // send the same normalized expression, not report the
        // descriptor invalid while saving succeeds.
        for (const expression of ["\uFEFF@daily", "\u00A00\u00A09 * * *\u00A0", " 0\t9  * * * "]) {
            const { expression: normalized, sync } = syncSchedulePreview(expression, "UTC", undefined)
            expect(sync).toEqual({ kind: "request" })
            expect(normalized).toBe(expression.includes("@") ? "@daily" : "0 9 * * *")
        }
    })
})

describe("schedulePreviewText", () => {
    const request = { kind: "request" } as const
    const success: SchedulePreviewState = {
        status: "success",
        next: new Date("2026-01-01T09:00:00Z"),
        timezone: "UTC",
        nextOffsetSeconds: 0,
    }

    it("passes through the synchronous outcomes", () => {
        expect(schedulePreviewText({ kind: "none" }, { status: "idle" }, "0 9 * * *", "UTC", true)).toBeNull()
        expect(schedulePreviewText(
            { kind: "message", message: "stored" }, { status: "idle" }, "0 9 * * *", "UTC", true,
        )).toBe("stored")
    })

    it("shows loading for runnable and configured schedules", () => {
        expect(schedulePreviewText(request, { status: "loading" }, "0 9 * * *", "UTC", true))
            .toContain("Loading schedule preview...")
        expect(schedulePreviewText(request, { status: "idle" }, "0 9 * * *", "UTC", false))
            .toMatch(/^Configured schedule: .* Loading schedule preview\.\.\.$/)
    })

    it("maps errors to advisory messages", () => {
        expect(schedulePreviewText(
            request,
            { status: "error", errorKind: "no_occurrence", message: "x" },
            "0 9 * * *", "UTC", true,
        )).toBe(cronScheduleOccurrenceWarningMessage("UTC"))
        expect(schedulePreviewText(
            request,
            { status: "error", errorKind: "unavailable", message: "x" },
            "0 9 * * *", "UTC", true,
        )).toBe(cronSchedulePreviewUnavailableMessage("UTC"))
    })

    it("renders the bridge message for classified invalid failures", () => {
        for (const errorKind of [
            "invalid_request",
            "invalid_expression",
            "invalid_timezone",
            "timezone_unavailable",
            "invalid",
        ] as const) {
            expect(schedulePreviewText(
                request,
                { status: "error", errorKind, message: `bridge wording for ${errorKind}` },
                "0 9 * * *", "UTC", true,
            )).toBe(`bridge wording for ${errorKind}`)
        }
    })

    it("shows the next occurrence only for a runnable schedule", () => {
        const runnable = schedulePreviewText(request, success, "0 9 * * *", "UTC", true)
        expect(runnable).toContain("Next cron occurrence:")
        expect(runnable).toContain("Preview is advisory")
        const configured = schedulePreviewText(request, success, "0 9 * * *", "UTC", false)
        expect(configured).toMatch(/^Configured schedule: /)
        expect(configured).not.toContain("Next cron occurrence")
    })

    it("renders the occurrence from the preview offset in the schedule zone", () => {
        // Rendering uses the offset the preview returned, not the
        // browser's Intl rules for the zone, so even a zone Intl
        // cannot resolve renders its wall time with its own label.
        const text = schedulePreviewText(request, {
            ...success,
            nextOffsetSeconds: 5 * 3600 + 30 * 60,
        }, "0 9 * * *", "Custom/Zone", true)
        expect(text).toContain("14:30")
        expect(text).toContain("(Custom/Zone)")
    })

    it("keeps the day-rule explanation in the preview line", () => {
        expect(schedulePreviewText(request, success, "0 9 1 * 1", "UTC", true))
            .toContain("Day rule:")
    })
})
