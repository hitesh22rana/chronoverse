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
