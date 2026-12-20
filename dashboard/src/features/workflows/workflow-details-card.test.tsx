// @vitest-environment jsdom

import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, expect, it } from "vitest"

import { getStatusMeta } from "@/features/jobs/job-status"
import type { Workflow } from "./types"
import { WorkflowDetailsCard } from "./workflow-details-card"

afterEach(() => {
    cleanup()
})

const workflow = (overrides: Partial<Workflow> = {}): Workflow => ({
    id: "w1",
    name: "Nightly container",
    kind: "CONTAINER",
    payload: JSON.stringify({ image: "alpine:latest" }),
    build_status: "COMPLETED",
    schedule: { cron_expression: "*/15 * * * *", timezone: "UTC" },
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

it("shows the schedule cadence and timezone as separate fields in every state", () => {
    for (const overrides of [
        {},
        { build_status: "QUEUED" },
        { build_status: "FAILED" },
        { build_status: "COMPLETED", terminated_at: "2026-01-02T00:00:00Z" },
    ]) {
        const view = renderCard(overrides)
        expect(screen.getByText("every 15 minutes")).toBeTruthy()
        expect(screen.getByText("UTC")).toBeTruthy()
        view.unmount()
    }
})

it("falls back to the quoted expression when no cadence label applies", () => {
    renderCard({ schedule: { cron_expression: "0 0 13 * 5", timezone: "UTC" } })
    expect(screen.getByText(
        (_, element) => element?.tagName === "SPAN" && element.textContent === 'Cron "0 0 13 * 5"',
    )).toBeTruthy()
})

it("shows the server-recorded stopped state for a runnable quiesced workflow", () => {
    renderCard({ schedule_quiesced_at: "2026-01-02T00:00:00Z" })
    expect(screen.getByText(
        (_, element) => element?.tagName === "SPAN" && element.textContent === "Scheduling stopped · no future occurrence",
    )).toBeTruthy()
})

it("hides the server quiesced state for non-runnable workflows", () => {
    for (const overrides of [
        { build_status: "QUEUED" },
        { build_status: "COMPLETED", terminated_at: "2026-01-02T00:00:00Z" },
    ]) {
        const view = renderCard({ schedule_quiesced_at: "2026-01-02T00:00:00Z", ...overrides })
        expect(screen.queryByText(/Scheduling stopped/)).toBeNull()
        view.unmount()
    }
})
