// @vitest-environment jsdom

import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"

import { getStatusMeta } from "@/features/jobs/job-status"
import type { Workflow } from "./types"
import { WorkflowDetailsCard } from "./workflow-details-card"

afterEach(() => {
    cleanup()
    vi.useRealTimers()
})

const workflow = (overrides: Partial<Workflow> = {}): Workflow => ({
    id: "w1",
    name: "Nightly container",
    kind: "CONTAINER",
    payload: JSON.stringify({ image: "alpine:latest" }),
    build_status: "COMPLETED",
    cron_expression: "*/15 * * * *",
    timezone: "UTC",
    consecutive_job_failures_count: 0,
    max_consecutive_job_failures_allowed: 3,
    log_retention: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    config_revision: 1,
    ...overrides,
})

function renderCard(overrides: Partial<Workflow> = {}) {
    return render(
        <WorkflowDetailsCard
            workflow={workflow(overrides)}
            status="COMPLETED"
            statusMeta={getStatusMeta("COMPLETED")}
            isAnalyticsLoading={false}
            isAnalyticsFetching={false}
            onRetryAnalytics={() => {}}
        />,
    )
}

it("refreshes the next cron occurrence on the minute tick instead of going stale", () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date("2026-01-01T00:00:30Z"))
    renderCard()
    expect(screen.getByText(/^Next cron occurrence:/).textContent).toContain("00:15")

    act(() => {
        vi.advanceTimersByTime(15 * 60_000)
    })
    expect(screen.getByText(/^Next cron occurrence:/).textContent).toContain("00:30")
})

it("hides the next cron occurrence for non-runnable workflows", () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date("2026-01-01T00:00:30Z"))
    for (const overrides of [
        { build_status: "QUEUED" },
        { build_status: "STARTED" },
        { build_status: "FAILED" },
        { build_status: "COMPLETED", terminated_at: "2026-01-02T00:00:00Z" },
    ]) {
        const view = renderCard(overrides)
        // The configured schedule still shows; only the preview is hidden.
        expect(screen.getByText("every 15 minutes (UTC)")).toBeTruthy()
        expect(screen.queryByText(/^Next cron occurrence:/)).toBeNull()
        view.unmount()
    }
})

it("labels the preview as the next cron occurrence in the stored timezone", () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date("2026-01-01T00:00:30Z"))
    renderCard({ timezone: "America/New_York" })
    expect(screen.getByText("every 15 minutes (America/New_York)")).toBeTruthy()
    expect(screen.getByText(/^Next cron occurrence:/).textContent)
        .toContain("(America/New_York)")
})

it("caveats the preview as browser timezone data, like the schedule form", () => {
    // The occurrence is computed from the browser's Intl data, which can
    // lag the server's (e.g. America/Winnipeg around a tzdata change):
    // the label must not present it as the server's authoritative next
    // run.
    vi.useFakeTimers()
    vi.setSystemTime(new Date("2026-01-01T00:00:30Z"))
    renderCard({ timezone: "America/Winnipeg" })
    const preview = screen.getByText(/^Next cron occurrence:/).textContent
    expect(preview).toContain("(America/Winnipeg)")
    expect(preview).toContain("Preview uses your browser's timezone data")
})

it("browser no-occurrence preview is advisory and never claims scheduling stopped (tz skew: browser older than server)", () => {
    // Browser data shows no occurrence, but the server has not recorded
    // quiescence (its newer tzdata may schedule fine): no stopped claim.
    renderCard({ cron_expression: "30 2 */100 10 */7", timezone: "Australia/Sydney" })
    expect(screen.getByText(
        "Preview: your browser's timezone data shows no future occurrence in Australia/Sydney; the server's timezone data is authoritative for scheduling.",
    )).toBeTruthy()
    expect(screen.queryByText(/^No upcoming occurrence:/)).toBeNull()
    expect(screen.queryByText(/no automatic run is scheduled/)).toBeNull()
})

it("server-recorded quiescence is authoritative even when browser preview shows an occurrence (tz skew: server stopped, browser disagrees)", () => {
    renderCard({ schedule_quiesced_at: "2026-01-02T00:00:00Z" })
    expect(screen.getByText(
        "No upcoming occurrence: the server found no future occurrence for this schedule in UTC and stopped automatic scheduling. Update the schedule to resume automatic runs.",
    )).toBeTruthy()
    expect(screen.queryByText(/^Next cron occurrence:/)).toBeNull()
})

it("hides the server quiesced state for non-runnable workflows", () => {
    for (const overrides of [
        { build_status: "QUEUED" },
        { build_status: "COMPLETED", terminated_at: "2026-01-02T00:00:00Z" },
    ]) {
        const view = renderCard({ schedule_quiesced_at: "2026-01-02T00:00:00Z", ...overrides })
        expect(screen.queryByText(/^No upcoming occurrence:/)).toBeNull()
        view.unmount()
    }
})

it("says the occurrence cannot be previewed when Intl does not know the stored zone", async () => {
    const original = Intl.DateTimeFormat
    ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = function (
        locales?: string | string[],
        options?: Intl.DateTimeFormatOptions,
    ) {
        if (options?.timeZone === "America/Coyhaique") {
            throw new RangeError("Invalid time zone specified: America/Coyhaique")
        }
        return new original(locales, options)
    }
    vi.resetModules()
    try {
        // Fresh modules, so the preview-capability cache starts empty.
        const { WorkflowDetailsCard: FreshCard } = await import("./workflow-details-card")
        render(
            <FreshCard
                workflow={workflow({ cron_expression: "0 0 * * *", timezone: "America/Coyhaique" })}
                status="COMPLETED"
                statusMeta={getStatusMeta("COMPLETED")}
                isAnalyticsLoading={false}
                isAnalyticsFetching={false}
                onRetryAnalytics={() => {}}
            />,
        )
        expect(screen.getByText(/cannot be previewed in this browser/)).toBeTruthy()
        expect(screen.queryByText(/^Next cron occurrence:/)).toBeNull()
    } finally {
        ;(Intl as { DateTimeFormat: unknown }).DateTimeFormat = original
        vi.resetModules()
    }
})
