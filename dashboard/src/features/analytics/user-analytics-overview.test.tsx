// @vitest-environment jsdom
/**
 * Mounted analytics tests render the real charts. jsdom has no layout, so the
 * recharts container is handed the box a browser would measure; nothing else
 * about the chart is stubbed.
 */
import { cleanup, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { UserAnalyticsOverview } from "@/features/analytics/user-analytics-overview"
import type { UserAnalytics } from "@/features/analytics/types"

/** Chart size recharts cannot measure for itself in jsdom. */
const CHART_RECT = {
    width: 800, height: 400, top: 0, left: 0, right: 800, bottom: 400, x: 0, y: 0,
    toJSON: () => ({}),
} as DOMRect

const originalGetBoundingClientRect = Element.prototype.getBoundingClientRect
const originalClientWidth = Object.getOwnPropertyDescriptor(Element.prototype, "clientWidth")
const originalClientHeight = Object.getOwnPropertyDescriptor(Element.prototype, "clientHeight")

function installChartLayout() {
    // Recharts observes its container with a ResizeObserver, which jsdom lacks.
    if (!("ResizeObserver" in globalThis)) {
        class ResizeObserverStub {
            observe() {}
            unobserve() {}
            disconnect() {}
        }
        vi.stubGlobal("ResizeObserver", ResizeObserverStub)
    }
    // Without a measured size the container renders nothing at all, so the
    // charts never draw; give it the box a browser would.
    Element.prototype.getBoundingClientRect = function () {
        const element = this as Element
        return element.classList.contains("recharts-responsive-container")
            ? CHART_RECT
            : originalGetBoundingClientRect.call(element)
    }
    // Recharts 3.11 measures the content box from client sizes, not the rect.
    Object.defineProperty(Element.prototype, "clientWidth", {
        configurable: true,
        get() {
            return (this as Element).classList.contains("recharts-responsive-container")
                ? CHART_RECT.width
                : originalClientWidth?.get?.call(this) ?? 0
        },
    })
    Object.defineProperty(Element.prototype, "clientHeight", {
        configurable: true,
        get() {
            return (this as Element).classList.contains("recharts-responsive-container")
                ? CHART_RECT.height
                : originalClientHeight?.get?.call(this) ?? 0
        },
    })
}

const analytics: UserAnalytics = {
    total_workflows: 4,
    total_jobs: 12,
    total_joblogs: 30,
    total_job_execution_duration_ms: 3660000,
    total_logged_jobs: 10,
    total_terminal_duration_ms: 1200000,
    total_terminal_logs: 20,
    workflow_kinds: [
        {
            kind: "CONTAINER",
            total_workflows: 2,
            total_jobs: 8,
            total_joblogs: 20,
            total_job_execution_duration_ms: 2400000,
            total_logged_jobs: 6,
            total_terminal_duration_ms: 800000,
            total_terminal_logs: 12,
        },
        {
            kind: "HEARTBEAT",
            total_workflows: 2,
            total_jobs: 4,
            total_joblogs: 10,
            total_job_execution_duration_ms: 1260000,
            total_logged_jobs: 4,
            total_terminal_duration_ms: 400000,
            total_terminal_logs: 8,
        },
    ],
    top_workflows: [
        {
            workflow_id: "w1",
            workflow_name: "Nightly container rebuild and publish",
            kind: "CONTAINER",
            total_jobs: 8,
            total_joblogs: 20,
            total_job_execution_duration_ms: 2400000,
            total_logged_jobs: 6,
            total_terminal_duration_ms: 800000,
            total_terminal_logs: 12,
        },
        {
            workflow_id: "w2",
            workflow_name: "API heartbeat",
            kind: "HEARTBEAT",
            total_jobs: 4,
            total_joblogs: 10,
            total_job_execution_duration_ms: 1260000,
            total_logged_jobs: 4,
            total_terminal_duration_ms: 400000,
            total_terminal_logs: 8,
        },
    ],
}

function renderOverview(data: UserAnalytics) {
    return render(<UserAnalyticsOverview analytics={data} />)
}

/** The headline card for one metric, with its stated total and derived rate. */
function metric(label: string) {
    const card = screen.getByText(label).closest("[data-slot=card]")?.querySelector("[data-slot=card-content]")
    if (!card) throw new Error(`no metric card for ${label}`)
    const [value, helper] = card.querySelectorAll("p")
    return { value: value?.textContent, helper: helper?.textContent }
}

/** The workflow names inside the ranking bars, in ranked order. */
const barNames = (container: HTMLElement) =>
    Array.from(container.querySelectorAll("[data-bar-name]")).map((node) => node.textContent)

const barValues = (container: HTMLElement) =>
    Array.from(container.querySelectorAll("[data-bar-value]")).map((node) => node.textContent)

beforeEach(() => {
    installChartLayout()
})

afterEach(() => {
    cleanup()
    Element.prototype.getBoundingClientRect = originalGetBoundingClientRect
    if (originalClientWidth) Object.defineProperty(Element.prototype, "clientWidth", originalClientWidth)
    if (originalClientHeight) Object.defineProperty(Element.prototype, "clientHeight", originalClientHeight)
    vi.unstubAllGlobals()
})

it("states the account totals and the rates derived from them", () => {
    renderOverview(analytics)

    expect(metric("Workflows")).toEqual({ value: "4", helper: "~3 jobs per workflow · lifetime incl. deleted" })
    expect(metric("Terminal jobs")).toEqual({ value: "12", helper: "Completed, failed, or canceled after starting" })
    expect(metric("Captured logs")).toEqual({ value: "30", helper: "~2 logs per logged job (final attempt)" })
    expect(metric("Execution time")).toEqual({
        value: "1h 1m",
        helper: "All attempts incl. retries · 1m 40s avg terminal runtime (final attempt)",
    })
})

it("shows no logged jobs yet when logs exist but no final attempt captured any", () => {
    renderOverview({ ...analytics, total_logged_jobs: 0, total_terminal_logs: 0 })

    expect(metric("Captured logs")).toEqual({ value: "30", helper: "No logged jobs yet" })
})

it("scopes the derived rates to final attempts amid retry activity", () => {
    // One completed 1s job (1 final log) beside an unfinished job whose
    // settled retry contributed 60s and 100 lines to the all-attempts totals.
    renderOverview({
        ...analytics,
        total_jobs: 1,
        total_joblogs: 101,
        total_job_execution_duration_ms: 61000,
        total_logged_jobs: 1,
        total_terminal_duration_ms: 1000,
        total_terminal_logs: 1,
    })

    expect(metric("Captured logs")).toEqual({ value: "101", helper: "~1 log per logged job (final attempt)" })
    expect(metric("Execution time")).toEqual({
        value: "1m 1s",
        helper: "All attempts incl. retries · 1s avg terminal runtime (final attempt)",
    })
})

it("shows no terminal jobs yet when only retry-attempt duration has settled", () => {
    renderOverview({ ...analytics, total_jobs: 0 })

    expect(metric("Terminal jobs")).toEqual({ value: "0", helper: "No terminal jobs yet" })
    expect(metric("Execution time")).toEqual({ value: "1h 1m", helper: "No terminal jobs yet" })
})

it("shows no logged jobs yet when only retry-attempt logs have settled", () => {
    renderOverview({ ...analytics, total_jobs: 0, total_logged_jobs: 0, total_terminal_logs: 0 })

    expect(metric("Captured logs")).toEqual({ value: "30", helper: "No logged jobs yet" })
})

it("labels a workload kind that arrived without a name", () => {
    renderOverview({
        ...analytics,
        workflow_kinds: [{ ...analytics.workflow_kinds[0], kind: "" }],
    })

    expect(screen.getAllByText("Unknown kind").length).toBeGreaterThan(0)
})

it("draws the workload mix with a total in the middle and a kind per slice", () => {
    const { container } = renderOverview(analytics)

    // The pie's own label states the total the slices add up to.
    const centre = Array.from(container.querySelectorAll("tspan")).map((node) => node.textContent)
    expect(centre).toContain("12")
    expect(centre).toContain("terminal jobs")
    const labels = container.querySelectorAll("tspan")
    const total = Array.from(labels).find((node) => node.textContent === "12")!
    const caption = Array.from(labels).find((node) => node.textContent === "terminal jobs")!
    const centreX = String(CHART_RECT.width / 2)
    const centreY = String(CHART_RECT.height / 2)
    expect(total.getAttribute("x")).toBe(centreX)
    expect(total.getAttribute("y")).toBe(centreY)
    expect(caption.getAttribute("x")).toBe(centreX)
    expect(caption.getAttribute("y")).toBe(String(CHART_RECT.height / 2 + 22))
    // Each slice carries its kind and count inside the ring.
    const sliceLabels = Array.from(container.querySelectorAll("[data-slice-label]")).map(
        (node) => node.textContent,
    )
    expect(sliceLabels).toEqual(["Container", "Heartbeat"])
})

it("omits the inside label for a slice too small to fit it", () => {
    const { container } = renderOverview({
        ...analytics,
        workflow_kinds: [
            { ...analytics.workflow_kinds[0], total_jobs: 100 },
            { ...analytics.workflow_kinds[1], total_jobs: 1 },
        ],
    })

    const sliceLabels = Array.from(container.querySelectorAll("[data-slice-label]")).map(
        (node) => node.textContent,
    )
    expect(sliceLabels).toEqual(["Container"])
})

it("animates the disc in on a visible document without a motion preference", async () => {
    Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true })
    vi.stubGlobal("matchMedia", (query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }))

    const { container } = renderOverview(analytics)

    expect(Array.from(container.querySelectorAll("[data-slice-label]")).map((node) => node.textContent)).toEqual([
        "Container",
        "Heartbeat",
    ])
    await waitFor(
        () => expect((container.querySelector("[data-bar-fill]") as HTMLElement).style.width).toBe("100%"),
        { timeout: 3000 },
    )
    Reflect.deleteProperty(document, "visibilityState")
})

it("renders the disc without animating when reduced motion is preferred", () => {
    Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true })
    vi.stubGlobal("matchMedia", (query: string) => ({
        matches: query.includes("(prefers-reduced-motion: reduce)"),
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }))

    const { container } = renderOverview(analytics)

    expect(Array.from(container.querySelectorAll("[data-slice-label]")).map((node) => node.textContent)).toEqual([
        "Container",
        "Heartbeat",
    ])
    Reflect.deleteProperty(document, "visibilityState")
})

it("ranks the busiest workflows with names inside the bars", () => {
    const { container } = renderOverview(analytics)

    expect(screen.getByText("Most active workflows")).toBeTruthy()
    expect(screen.getByText("Top 10 ranked by durable terminal-job count")).toBeTruthy()
    expect(container.querySelectorAll("[data-workflow-bar]")).toHaveLength(2)
    expect(barNames(container)).toEqual(["Nightly container rebuild and publish", "API heartbeat"])
    expect(barValues(container)).toEqual(["8", "4"])
})

it("keeps only the ten busiest workflows on the ranking chart", () => {
    const ranked = Array.from({ length: 12 }, (_, index) => ({
        workflow_id: `w${index}`,
        workflow_name: `Workflow ${index + 1}`,
        kind: "CONTAINER",
        total_jobs: 12 - index,
        total_joblogs: index,
        total_job_execution_duration_ms: index,
        total_logged_jobs: index,
        total_terminal_duration_ms: index,
        total_terminal_logs: index,
    }))
    const { container } = renderOverview({ ...analytics, top_workflows: ranked })

    expect(container.querySelectorAll("[data-workflow-bar]")).toHaveLength(10)
    expect(barNames(container)).toHaveLength(10)
    expect(barNames(container)).toContain("Workflow 10")
    expect(barNames(container)).not.toContain("Workflow 11")
})

it("leaves out a workflow kind that has not finished a job", () => {
    renderOverview({
        ...analytics,
        workflow_kinds: [{ ...analytics.workflow_kinds[0], total_jobs: 0 }],
    })

    expect(screen.getByText("No terminal job activity yet")).toBeTruthy()
    // The ranking chart has its own activity to show.
    expect(screen.queryByText("No workflow activity yet")).toBeNull()
})

it("says so instead of averaging nothing when no job has run", () => {
    renderOverview({
        total_workflows: 0,
        total_jobs: 0,
        total_joblogs: 0,
        total_job_execution_duration_ms: 0,
        total_logged_jobs: 0,
        total_terminal_duration_ms: 0,
        total_terminal_logs: 0,
        workflow_kinds: [],
        top_workflows: [],
    })

    expect(screen.getByText("No terminal job activity yet")).toBeTruthy()
    expect(screen.getByText("No workflow activity yet")).toBeTruthy()
    expect(screen.getByText("No terminal jobs recorded")).toBeTruthy()
    expect(screen.getByText("No logged jobs yet")).toBeTruthy()
    expect(metric("Execution time")).toEqual({ value: "0s", helper: "No terminal jobs yet" })
})
