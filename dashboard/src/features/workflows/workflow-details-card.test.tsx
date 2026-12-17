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

it("refreshes the next run on the minute tick instead of going stale", () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date("2026-01-01T00:00:30Z"))
    renderCard()
    expect(screen.getByText(/^Next run:/).textContent).toContain("00:15")

    act(() => {
        vi.advanceTimersByTime(15 * 60_000)
    })
    expect(screen.getByText(/^Next run:/).textContent).toContain("00:30")
})

it("shows a placeholder instead of an empty schedule when the expression is absent", () => {
    renderCard({ cron_expression: "" })
    expect(screen.getByText("No schedule")).toBeTruthy()
    expect(screen.queryByText(/on cron schedule/)).toBeNull()
    expect(screen.queryByText(/^Next run:/)).toBeNull()
})

it("renders an omitted timezone as UTC in the schedule and next run", () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date("2026-01-01T00:00:30Z"))
    renderCard({ timezone: "" })
    expect(screen.getByText("every 15 minutes (UTC)")).toBeTruthy()
    expect(screen.getByText(/^Next run:/).textContent).toContain("(UTC)")
})
