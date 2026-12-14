import { describe, expect, it } from "vitest"

import {
    formatAverageTerminalRuntime,
    formatJobsPerWorkflow,
    formatTerminalLogsPerLoggedJob,
    formatWorkflowKind,
    truncateWorkflowLabel,
    formatInteger,
    withTerminalJobActivity,
} from "./analytics-utils"

describe("analytics utilities", () => {

    it("formats omitted or invalid counters as zero", () => {
        expect(formatInteger()).toBe("0")
        expect(formatInteger(Number.NaN)).toBe("0")
        expect(formatInteger(1000)).toBe("1,000")
    })

    it("turns workflow kinds into readable labels", () => {
        expect(formatWorkflowKind("CONTAINER")).toBe("Container")
        expect(formatWorkflowKind("HTTP_HEARTBEAT")).toBe("Http Heartbeat")
        expect(formatWorkflowKind("IMAGE")).toBe("Image")
    })

    it("only includes workflow kinds with terminal-job activity", () => {
        const workflowKinds = [
            { kind: "HEARTBEAT", total_jobs: 0 },
            { kind: "CONTAINER", total_jobs: 2 },
        ]

        expect(withTerminalJobActivity(workflowKinds)).toEqual([
            { kind: "CONTAINER", total_jobs: 2 },
        ])
        expect(withTerminalJobActivity([{ kind: "HEARTBEAT", total_jobs: 0 }])).toEqual([])
    })

    it("formats jobs per workflow as a safe whole-number approximation", () => {
        expect(formatJobsPerWorkflow(286, 19)).toBe("~15 jobs per workflow")
        expect(formatJobsPerWorkflow(1, 10)).toBe("<1 job per workflow")
        expect(formatJobsPerWorkflow(1, 1)).toBe("~1 job per workflow")
        expect(formatJobsPerWorkflow(0, 10)).toBeNull()
        expect(formatJobsPerWorkflow(10, 0)).toBeNull()
        expect(formatJobsPerWorkflow(Number.NaN, 10)).toBeNull()
    })

    it("formats the average terminal runtime from terminal-scoped totals only", () => {
        expect(formatAverageTerminalRuntime(1000, 1)).toBe("1s")
        expect(formatAverageTerminalRuntime(90000, 3)).toBe("30s")
        expect(formatAverageTerminalRuntime(0, 2)).toBe("0s")
        expect(formatAverageTerminalRuntime(1000, 0)).toBeNull()
        expect(formatAverageTerminalRuntime(-1, 2)).toBeNull()
        expect(formatAverageTerminalRuntime(Number.NaN, 2)).toBeNull()
        expect(formatAverageTerminalRuntime(1000, Number.NaN)).toBeNull()
    })

    it("formats logs per logged job from terminal-scoped totals only", () => {
        expect(formatTerminalLogsPerLoggedJob(1, 1)).toBe("~1 log per logged job")
        expect(formatTerminalLogsPerLoggedJob(9, 3)).toBe("~3 logs per logged job")
        expect(formatTerminalLogsPerLoggedJob(1, 10)).toBe("<1 log per logged job")
        expect(formatTerminalLogsPerLoggedJob(0, 1)).toBeNull()
        expect(formatTerminalLogsPerLoggedJob(1, 0)).toBeNull()
        expect(formatTerminalLogsPerLoggedJob(Number.NaN, 1)).toBeNull()
    })

    it("only truncates workflow labels that exceed the chart limit", () => {
        expect(truncateWorkflowLabel("short-workflow")).toBe("short-workflow")
        expect(truncateWorkflowLabel("workflow-name-that-is-too-long")).toBe("workflow-name-tha…")
    })
})
