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

it("shows the explicit no-upcoming-occurrence state when the browser knows the zone but shows no occurrence", () => {
    // October 1 is a Sunday only when it is Sydney's spring-forward
    // Sunday, so 02:30 that day never occurs there as far as the
    // browser's timezone data knows. The runnable card must show the
    // explicit stopped state — not the form's save advisory, and not a
    // silently omitted line — since the server's quiesce alert is
    // best-effort and this state is what keeps it visible.
    renderCard({ cron_expression: "30 2 */100 10 */7", timezone: "Australia/Sydney" })
    expect(screen.getByText(
        "No upcoming occurrence: this schedule has no future occurrence in Australia/Sydney as far as your browser's timezone data shows, so no automatic run is scheduled. Update the schedule to resume automatic runs.",
    )).toBeTruthy()
    expect(screen.queryByText(/^Next cron occurrence:/)).toBeNull()
    expect(screen.queryByText(/cannot be previewed in this browser/)).toBeNull()
    expect(screen.queryByText(/You can still save/)).toBeNull()
})

it("hides the no-upcoming-occurrence state for non-runnable workflows", () => {
    for (const overrides of [
        { build_status: "QUEUED" },
        { build_status: "COMPLETED", terminated_at: "2026-01-02T00:00:00Z" },
    ]) {
        const view = renderCard({
            cron_expression: "30 2 */100 10 */7",
            timezone: "Australia/Sydney",
            ...overrides,
        })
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
